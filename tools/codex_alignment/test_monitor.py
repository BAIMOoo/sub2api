import copy
import datetime
import hashlib
import io
import http.client
import json
from pathlib import Path
import socket
import ssl
import tempfile
import threading
import time
import unittest
from unittest.mock import patch

from tools.codex_alignment.capture import Budget, Capture, connect_upstream, parse_hello, read_head, resolve_egress, socks_connect
from tools.codex_alignment.protocol import completion
from tools.codex_alignment.runner import (apply_reasoning_coverage, compaction_observed, gateway,
                                          native, native_answer_matches, native_budget_diagnostics,
                                          native_failure_reason, reasoning_replay_observed,
                                          replay_native, repository_state, Runner)
from tools.codex_alignment.evidence import (atomic_json, compare_replay, decode_body, differences,
                                            http_evidence, retain, sanitize, ticket)
from tools.codex_alignment.notifications import Outbox, read_env
from tools.codex_alignment.schedule import Schedule, lock
from tools.codex_alignment.keeper_overlay import adapter
from tools.codex_alignment.evidence import digest

SECRET = 'synthetic-test-key-only-01234567890123456789'


class EvidenceTests(unittest.TestCase):
    def test_redaction_retains_unknown_structure(self):
        raw = {'instructions': 'private-canary', 'future': {'new_field': 'private-canary'},
               'access_token': 'never-store-this', 'cookie': 'cookie-value', 'max_output_tokens': 10}
        out = sanitize(SECRET, raw)
        self.assertNotIn('private-canary', json.dumps(out))
        self.assertNotIn('never-store-this', json.dumps(out))
        self.assertEqual(out['instructions'], out['future']['new_field'])
        changed = sanitize(SECRET, {**raw, 'future': {'new_field': 'different'}})
        self.assertTrue(any('future.new_field' in p for p in differences(out, changed)))
        self.assertEqual(out['max_output_tokens'], 10)

    def evidence(self):
        identity = '12345678-1234-1234-1234-123456789012'
        return http_evidence(SECRET, 'POST', '/backend-api/codex/responses',
                             [('Host', 'chatgpt.com'), ('Authorization', 'Bearer must-not-persist'),
                              ('session-id', identity), ('Content-Length', '45')],
                             {'model': 'test-model', 'prompt_cache_key': identity, 'input': []}, 45, 'test')

    def test_body_header_order_and_identity_drift_are_not_passes(self):
        baseline = self.evidence()
        self.assertEqual(compare_replay(baseline, baseline)['status'], 'pass')
        for mutate in (
            lambda e: e['body'].update(new_unknown=True),
            lambda e: e['header_order'].reverse(),
            lambda e: e['identity_checks'].update(session_matches_cache=False),
            lambda e: e['headers'].update(originator='unexpected'),
            lambda e: e['identity_formats'].update({'session-id': 'other:5'}),
        ):
            changed = copy.deepcopy(baseline)
            mutate(changed)
            self.assertEqual(compare_replay(baseline, changed)['status'], 'drift')
        self.assertEqual(compare_replay(baseline, None)['status'], 'unverified')
        self.assertNotIn('must-not-persist', json.dumps(baseline))

    def test_dynamic_compressed_size_is_visible_but_not_a_regression(self):
        baseline = self.evidence()
        changed = copy.deepcopy(baseline)
        changed['headers']['content-length'] = '99'
        changed['wire_body_bytes'] = 99
        result = compare_replay(baseline, changed)
        self.assertEqual(result['status'], 'pass')
        self.assertFalse(result['wire_size_equal'])
        self.assertTrue(result['header_diff'])

    def test_linux_distro_user_agent_contract_normalizes_only_distro_name(self):
        identity = '12345678-1234-1234-1234-123456789012'
        body = {'model': 'gpt-6-astra', 'prompt_cache_key': identity, 'input': []}
        make = lambda ua, src: http_evidence(
            SECRET, 'POST', '/backend-api/codex/responses',
            [('Host', 'chatgpt.com'), ('session-id', identity), ('User-Agent', ua)],
            body, 45, src)
        native = make('codex_exec/0.177.3 (Ubuntu 24.4.0; x86_64) unknown (codex_exec; 0.177.3)', 'native')
        gateway_alpine = make('codex_exec/0.177.3 (Alpine Linux 3.24.4; x86_64) unknown (codex_exec; 0.177.3)', 'gateway')
        self.assertEqual(native['user_agent_contract'], 'codex_exec/0.177.3 (<linux-os>; x86_64) unknown (codex_exec; 0.177.3)')
        self.assertEqual(native['user_agent_contract'], gateway_alpine['user_agent_contract'])
        self.assertNotIn('Ubuntu', json.dumps(native))
        self.assertNotIn('Alpine', json.dumps(gateway_alpine))
        same_contract = compare_replay(native, gateway_alpine)
        self.assertEqual(same_contract['status'], 'pass')
        self.assertEqual(same_contract['header_contract_diff'], [])
        self.assertTrue(any(p.startswith('$.user-agent') for p in same_contract['header_diff']))

        for drifted_ua in (
            'codex_exec/0.178.0 (Alpine Linux 3.24.4; x86_64) unknown (codex_exec; 0.178.0)',
            'codex_exec/0.177.3 (Alpine Linux 3.24.4; aarch64) unknown (codex_exec; 0.177.3)',
            'codex_exec/0.177.3 (Alpine Linux 3.24.4; x86_64) xterm (codex_exec; 0.177.3)',
            'codex_exec/0.177.3 (macOS 15.1; x86_64) unknown (codex_exec; 0.177.3)',
            'codex_cli_rs/0.177.3 (Alpine Linux 3.24.4; x86_64) unknown (codex_cli_rs; 0.177.3)',
            'curl/8.7.1',
        ):
            res = compare_replay(native, make(drifted_ua, 'gateway'))
            self.assertEqual(res['status'], 'drift', drifted_ua)
            self.assertTrue(any(p.startswith('$.user-agent') for p in res['header_contract_diff']), drifted_ua)

        legacy_gateway = copy.deepcopy(gateway_alpine)
        legacy_gateway.pop('user_agent_contract', None)
        self.assertEqual(compare_replay(native, legacy_gateway)['status'], 'drift')

    def test_0179_metadata_originator(self):
        sid = '11111111-1111-4111-8111-111111111111'
        iid = '22222222-2222-4222-8222-222222222222'
        turn = json.dumps({'installation_id': iid})
        pairs = [('version', '0.179.0'), ('originator', 'codex_exec'), ('session-id', sid),
                 ('x-codex-installation-id', iid), ('x-codex-turn-metadata', turn),
                 ('x-codex-exclude-stream-fields', 'delta.sequence_number,reasoning.added.encrypted_content'),
                 ('x-codex-exclude', 'tools,usage.attribution')]

        def sample(src, originator):
            meta = {'session_id': sid, 'x-codex-installation-id': iid, 'x-codex-turn-metadata': turn}
            if originator is not None:
                meta['originator'] = originator
            return http_evidence(SECRET, 'POST', '/backend-api/codex/responses', pairs,
                                 {'prompt_cache_key': sid, 'client_metadata': meta}, 45, src)

        for value, status in [('codex_exec', 'pass'), (None, 'unverified'), ('wrong', 'drift')]:
            with self.subTest(value=value):
                src = sample('native', value)
                dst = sample('gateway', value)
                self.assertEqual(compare_replay(src, dst)['status'], status)
                self.assertNotIn('wrong', json.dumps(src))
        self.assertEqual(compare_replay(sample('native', 'codex_exec'),
                                        sample('gateway', None))['status'], 'drift')

    def test_0177_headers_installation_id_and_stream_options_comparison(self):
        native_id = '11111111-1111-4111-8111-111111111111'
        gw_id = '22222222-2222-4222-8222-222222222222'
        install_native = '33333333-3333-4333-8333-333333333333'
        install_gw = '44444444-4444-4444-8444-444444444444'
        install_other = '55555555-5555-4555-8555-555555555555'
        install_hex32 = '44444444444444448444444444444444'

        def make(sid, iid, summary_delivery, src, *, header_turn_iid=None, body_turn_iid=None,
                 include_header_turn=True, include_body_turn=True, include_exclude_headers=True):
            header_turn = json.dumps({'installation_id': header_turn_iid or iid, 'session_id': sid}, separators=(',', ':'))
            body_turn = json.dumps({'installation_id': body_turn_iid or iid, 'session_id': sid}, separators=(',', ':'))
            pairs = [('version', '0.177.3')]
            if include_exclude_headers:
                pairs.extend((
                    ('x-codex-exclude-stream-fields', 'delta.sequence_number,reasoning.added.encrypted_content'),
                    ('x-codex-exclude', 'tools,usage.attribution'),
                ))
            if include_header_turn:
                pairs.append(('x-codex-turn-metadata', header_turn))
            pairs.extend((
                ('x-codex-installation-id', iid),
                ('session-id', sid),
                ('host', 'chatgpt.com'),
            ))
            client_metadata = {
                'session_id': sid,
                'x-codex-installation-id': iid,
            }
            if include_body_turn:
                client_metadata['x-codex-turn-metadata'] = body_turn
            return http_evidence(
                SECRET, 'POST', '/backend-api/codex/responses',
                pairs,
                {
                    'model': 'gpt-5.5',
                    'prompt_cache_key': sid,
                    'stream_options': {'reasoning_summary_delivery': summary_delivery},
                    'client_metadata': client_metadata,
                    'input': [],
                },
                45,
                src,
            )

        native_ev = make(native_id, install_native, 'sequential_cutoff', 'native')
        gateway_ev = make(gw_id, install_gw, 'sequential_cutoff', 'gateway')
        self.assertEqual(native_ev['headers']['x-codex-exclude'], 'tools,usage.attribution')
        self.assertNotIn(install_native, json.dumps(native_ev))
        self.assertNotIn(install_gw, json.dumps(gateway_ev))
        self.assertNotIn('installation_id', json.dumps(native_ev['headers']['x-codex-turn-metadata']))
        self.assertEqual(native_ev['identity_formats']['x-codex-installation-id'], 'uuid')
        self.assertTrue(gateway_ev['identity_checks']['metadata_installation_matches'])
        self.assertTrue(gateway_ev['identity_checks']['header_turn_metadata_installation_matches'])
        self.assertTrue(gateway_ev['identity_checks']['body_turn_metadata_installation_matches'])
        self.assertTrue(gateway_ev['identity_checks']['turn_metadata_installation_matches'])
        passed = compare_replay(native_ev, gateway_ev)
        self.assertEqual(passed['status'], 'pass')
        self.assertEqual(passed['header_contract_diff'], [])
        self.assertEqual(passed['identity_failures'], [])

        drifted_stream = make(gw_id, install_gw, 'immediate', 'gateway')
        self.assertEqual(compare_replay(native_ev, drifted_stream)['status'], 'drift')

        # Third-path installation_id mismatch in embedded JSON and/or wire header must report drift.
        for label, kwargs in (
            ('both_turn_metadata', {'header_turn_iid': install_other, 'body_turn_iid': install_other}),
            ('body_turn_metadata_only', {'header_turn_iid': install_gw, 'body_turn_iid': install_other}),
            ('header_turn_metadata_only', {'header_turn_iid': install_other, 'body_turn_iid': install_gw}),
        ):
            with self.subTest(case=label):
                drifted_turn = make(gw_id, install_gw, 'sequential_cutoff', 'gateway', **kwargs)
                self.assertNotIn(install_other, json.dumps(drifted_turn))
                self.assertFalse(drifted_turn['identity_checks']['turn_metadata_installation_matches'])
                res = compare_replay(native_ev, drifted_turn)
                self.assertEqual(res['status'], 'drift')
                self.assertIn('turn_metadata_installation_matches', res['identity_failures'])

        # 32-char hyphenless hex32 installation IDs must be rejected as drift (strict UUID required).
        hex32_gateway = make(gw_id, install_hex32, 'sequential_cutoff', 'gateway')
        hex32_native = make(native_id, install_hex32, 'sequential_cutoff', 'native')
        self.assertEqual(hex32_gateway['identity_formats']['x-codex-installation-id'], 'hex32')
        self.assertNotIn(install_hex32, json.dumps(hex32_gateway))
        for label, pair in (('gateway_hex32', (native_ev, hex32_gateway)), ('both_hex32', (hex32_native, hex32_gateway))):
            with self.subTest(case=label):
                res = compare_replay(*pair)
                self.assertEqual(res['status'], 'drift')
                self.assertIn('unexpected_identity_format:x-codex-installation-id', res['identity_failures'])

        drifted_install_fmt = copy.deepcopy(gateway_ev)
        drifted_install_fmt['identity_formats']['x-codex-installation-id'] = 'other:3'
        self.assertEqual(compare_replay(native_ev, drifted_install_fmt)['status'], 'drift')

        # Missing required 0.177.3 evidence fields must report unverified, never pass.
        for label, mutate in (
            ('missing_install_format', lambda e: e['identity_formats'].pop('x-codex-installation-id')),
            ('missing_metadata_install_check', lambda e: e['identity_checks'].pop('metadata_installation_matches')),
            ('missing_turn_install_check', lambda e: e['identity_checks'].pop('turn_metadata_installation_matches')),
            ('empty_identity_formats', lambda e: e['identity_formats'].clear()),
        ):
            with self.subTest(case=label):
                incomplete = copy.deepcopy(gateway_ev)
                mutate(incomplete)
                res = compare_replay(native_ev, incomplete)
                self.assertEqual(res['status'], 'unverified')
                self.assertEqual(res['reason'], 'missing_identity_evidence')
                self.assertTrue(res['missing_evidence'])

        # Missing required evidence on native side must also report unverified.
        incomplete_native = copy.deepcopy(native_ev)
        incomplete_native['identity_checks'].pop('turn_metadata_installation_matches')
        res = compare_replay(incomplete_native, gateway_ev)
        self.assertEqual(res['status'], 'unverified')
        self.assertIn('missing_native_identity_check:turn_metadata_installation_matches', res['missing_evidence'])

        # Native-side installation_id mismatch in embedded turn metadata or wire header must report drift, never pass.
        for label, kwargs, expected_check in (
            ('native_body_turn_metadata_only', {'header_turn_iid': install_native, 'body_turn_iid': install_other},
             'native:body_turn_metadata_installation_matches'),
            ('native_header_turn_metadata_only', {'header_turn_iid': install_other, 'body_turn_iid': install_native},
             'native:header_turn_metadata_installation_matches'),
            ('native_both_turn_metadata', {'header_turn_iid': install_other, 'body_turn_iid': install_other},
             'native:turn_metadata_installation_matches'),
        ):
            with self.subTest(case=label):
                drifted_native = make(native_id, install_native, 'sequential_cutoff', 'native', **kwargs)
                self.assertNotIn(install_other, json.dumps(drifted_native))
                self.assertFalse(drifted_native['identity_checks']['turn_metadata_installation_matches'])
                res = compare_replay(drifted_native, gateway_ev)
                self.assertEqual(res['status'], 'drift')
                self.assertIn('native:turn_metadata_installation_matches', res['identity_failures'])
                self.assertIn(expected_check, res['identity_failures'])

        # Symmetric omission of body or header turn metadata must never pass.
        for label, kwargs, expected_gw_gap, expected_native_gap in (
            ('both_omit_body_turn_metadata', {'include_body_turn': False},
             'missing_identity_check:body_turn_metadata_installation_matches',
             'missing_native_identity_check:body_turn_metadata_installation_matches'),
            ('both_omit_header_turn_metadata', {'include_header_turn': False},
             'missing_identity_check:header_turn_metadata_installation_matches',
             'missing_native_identity_check:header_turn_metadata_installation_matches'),
        ):
            with self.subTest(case=label):
                native_omitted = make(native_id, install_native, 'sequential_cutoff', 'native', **kwargs)
                gw_omitted = make(gw_id, install_gw, 'sequential_cutoff', 'gateway', **kwargs)
                res = compare_replay(native_omitted, gw_omitted)
                self.assertEqual(res['status'], 'unverified')
                self.assertEqual(res['reason'], 'missing_identity_evidence')
                self.assertIn(expected_gw_gap, res['missing_evidence'])
                self.assertIn(expected_native_gap, res['missing_evidence'])

        # Symmetric omission of fixed 0.177.3 exclude headers must report unverified, never pass.
        native_no_exclude = make(native_id, install_native, 'sequential_cutoff', 'native', include_exclude_headers=False)
        gw_no_exclude = make(gw_id, install_gw, 'sequential_cutoff', 'gateway', include_exclude_headers=False)
        res_no_exclude = compare_replay(native_no_exclude, gw_no_exclude)
        self.assertEqual(res_no_exclude['status'], 'unverified')
        self.assertEqual(res_no_exclude['reason'], 'missing_required_header_evidence')
        for gap in (
            'missing_required_header:x-codex-exclude-stream-fields',
            'missing_native_required_header:x-codex-exclude-stream-fields',
            'missing_required_header:x-codex-exclude',
            'missing_native_required_header:x-codex-exclude',
        ):
            self.assertIn(gap, res_no_exclude['missing_evidence'])

        # Asymmetric omission of fixed 0.177.3 exclude headers remains drift.
        self.assertEqual(compare_replay(native_ev, gw_no_exclude)['status'], 'drift')

    def test_body_diff_identifies_reasoning_item_without_exposing_values(self):
        identity = '12345678-1234-1234-1234-123456789012'
        common = {'model': 'test-model', 'prompt_cache_key': identity}
        reasoning = {
            'type': 'reasoning',
            'id': 'rs_private_identifier',
            'encrypted_content': 'PRIVATE_ENCRYPTED_CONTENT',
            'summary': [],
        }
        native = http_evidence(
            SECRET, 'POST', '/backend-api/codex/responses',
            [('Host', 'chatgpt.com'), ('session-id', identity)],
            {**common, 'input': [reasoning]}, 1, 'native')
        gateway = http_evidence(
            SECRET, 'POST', '/backend-api/codex/responses',
            [('Host', 'chatgpt.com'), ('session-id', identity)],
            {**common, 'input': [{k: v for k, v in reasoning.items() if k != 'id'}]}, 1, 'gateway')
        result = compare_replay(native, gateway)
        self.assertEqual(result['body_diff'], ['$.input[0].id:missing'])
        self.assertEqual(result['body_diff_details'], [{
            'path': '$.input[0].id:missing',
            'json_pointer': '/input/0/id',
            'item_index': 0,
            'item_type': 'reasoning',
            'field': 'id',
            'native_present': True,
            'gateway_present': False,
        }])
        self.assertNotIn('PRIVATE_', json.dumps(result))
        self.assertNotIn('rs_private_identifier', json.dumps(result))

    def test_internal_codex_exec_item_metadata_is_not_hidden_by_normalization(self):
        identity = '12345678-1234-1234-1234-123456789012'
        common = {'model': 'test-model', 'prompt_cache_key': identity}
        item = {
            'type': 'reasoning',
            'id': 'rs_private_identifier',
            'encrypted_content': 'opaque',
            'summary': [],
            'internal_chat_message_metadata_passthrough': {'turn_id': 'PRIVATE_TURN'},
        }
        native = http_evidence(
            SECRET, 'POST', '/backend-api/codex/responses',
            [('Host', 'chatgpt.com'), ('session-id', identity)],
            {**common, 'input': [item]}, 1, 'native')
        gateway = http_evidence(
            SECRET, 'POST', '/backend-api/codex/responses',
            [('Host', 'chatgpt.com'), ('session-id', identity)],
            {**common, 'input': [{k: v for k, v in item.items()
                                  if k != 'internal_chat_message_metadata_passthrough'}]},
            1, 'gateway')
        result = compare_replay(native, gateway)
        self.assertEqual(result['status'], 'drift')
        self.assertIn('$.input[0].internal_chat_message_metadata_passthrough:missing',
                      result['body_diff'])
        self.assertEqual(result['body_diff_details'][0]['item_type'], 'reasoning')
        self.assertTrue(result['body_diff_details'][0]['native_present'])
        self.assertFalse(result['body_diff_details'][0]['gateway_present'])
        self.assertNotIn('PRIVATE_TURN', json.dumps(result))

    def test_body_diff_details_report_presence_for_arbitrary_fields(self):
        identity = '12345678-1234-1234-1234-123456789012'
        common = {'model': 'test-model', 'prompt_cache_key': identity}
        native = http_evidence(
            SECRET, 'POST', '/backend-api/codex/responses',
            [('Host', 'chatgpt.com'), ('session-id', identity)],
            {**common, 'input': [{'type': 'reasoning', 'summary': [], 'future-field': True}]},
            1, 'native')
        gateway = http_evidence(
            SECRET, 'POST', '/backend-api/codex/responses',
            [('Host', 'chatgpt.com'), ('session-id', identity)],
            {**common, 'input': [{'type': 'reasoning'}]},
            1, 'gateway')
        result = compare_replay(native, gateway)
        for field in ('summary', 'future-field'):
            detail = next(item for item in result['body_diff_details']
                          if item['path'] == '$.input[0].' + field + ':missing')
            self.assertEqual(detail['json_pointer'], '/input/0/' + field)
            self.assertTrue(detail['native_present'])
            self.assertFalse(detail['gateway_present'])

    def test_body_diff_details_attach_context_to_value_changes(self):
        identity = '12345678-1234-1234-1234-123456789012'
        common = {'model': 'test-model', 'prompt_cache_key': identity}
        native = http_evidence(
            SECRET, 'POST', '/backend-api/codex/responses',
            [('Host', 'chatgpt.com'), ('session-id', identity)],
            {**common, 'input': [{'type': 'reasoning', 'id': 'rs_native'}]},
            1, 'native')
        gateway = http_evidence(
            SECRET, 'POST', '/backend-api/codex/responses',
            [('Host', 'chatgpt.com'), ('session-id', identity)],
            {**common, 'input': [{'type': 'reasoning', 'id': 'rs_gateway'}]},
            1, 'gateway')
        result = compare_replay(native, gateway)
        detail = next(item for item in result['body_diff_details']
                      if item['path'].endswith('.id.$hmac:value'))
        self.assertEqual(detail['json_pointer'], '/input/0/id')
        self.assertEqual(detail['field'], 'id')
        self.assertTrue(detail['native_present'])
        self.assertTrue(detail['gateway_present'])

    def test_input_length_diff_is_count_only(self):
        identity = '12345678-1234-1234-1234-123456789012'
        common = {'model': 'test-model', 'prompt_cache_key': identity}
        native = http_evidence(
            SECRET, 'POST', '/backend-api/codex/responses',
            [('Host', 'chatgpt.com'), ('session-id', identity)],
            {**common, 'input': [{'type': 'reasoning', 'id': 'rs_private'}]},
            1, 'native')
        gateway = http_evidence(
            SECRET, 'POST', '/backend-api/codex/responses',
            [('Host', 'chatgpt.com'), ('session-id', identity)],
            {**common, 'input': []},
            1, 'gateway')
        result = compare_replay(native, gateway)
        self.assertEqual(result['body_diff'], ['$.input:length'])
        self.assertEqual(result['body_diff_details'], [{
            'path': '$.input:length',
            'json_pointer': '/input',
            'item_type': 'input',
            'field': 'length',
            'native_present': True,
            'gateway_present': True,
            'native_length': 1,
            'gateway_length': 0,
        }])

    def test_zstd_is_bounded_and_decodes_without_content_size(self):
        import zstandard
        raw = zstandard.ZstdCompressor(write_content_size=False).compress(b'{"a":1}')
        self.assertEqual(decode_body([('Content-Encoding', 'zstd')], raw), {'a': 1})
        body = {'prompt': 'x' * 100000}
        raw = zstandard.ZstdCompressor(write_content_size=False).compress(json.dumps(body).encode())
        self.assertEqual(decode_body([('Content-Encoding', 'zstd')], raw), body)
        huge = zstandard.ZstdCompressor().compress(b'x' * ((2 << 20) + 1))
        with self.assertRaises(ValueError):
            decode_body([('Content-Encoding', 'zstd')], huge)

    def test_retention_preserves_incidents_baselines_and_partial_runs(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            now = 100 * 86400
            atomic_json(root / 'runs/normal/report.json', {'finished_at': 0, 'status': 'pass'})
            atomic_json(root / 'runs/incident/report.json', {'finished_at': 20 * 86400, 'status': 'drift'})
            atomic_json(root / 'baselines/approved.json', {'at': 0})
            atomic_json(root / 'runs/partial/progress.json', {'at': 0})
            atomic_json(root / 'binaries/old/codex', {'irrelevant': 'x' * 10000})
            retain(root, now=now)
            self.assertFalse((root / 'runs/normal').exists())
            self.assertTrue((root / 'runs/incident/report.json').exists())
            self.assertTrue((root / 'baselines/approved.json').exists())
            self.assertTrue((root / 'runs/partial/progress.json').exists())
            self.assertLess(retain(root, now=now), 1000)
            with self.assertRaises(ValueError):
                retain(root, now=now, max_bytes=1)


class QueueTests(unittest.TestCase):
    def test_push_burst_coalesces_without_losing_changes_during_run(self):
        with tempfile.TemporaryDirectory() as tmp:
            q = Schedule(Path(tmp) / 'queue.json')
            now = datetime.datetime(2026, 10, 18, 0, 0, tzinfo=datetime.timezone.utc).timestamp()
            q.observe('commit1', now)
            q.observe('commit2', now + 100)
            self.assertFalse(q.due(now + 301))
            self.assertTrue(q.due(now + 401))
            q.started('commit2', now + 401)
            q.observe('commit3', now + 402)
            q.finished('commit2')
            self.assertEqual(q.state['pending'], 'commit3')
            self.assertTrue(q.due(now + 703))

    def test_daily_backstop_and_exclusive_lock(self):
        with tempfile.TemporaryDirectory() as tmp:
            q = Schedule(Path(tmp) / 'queue.json')
            now = datetime.datetime(2026, 10, 18, 1, 0, tzinfo=datetime.timezone.utc).timestamp()
            self.assertTrue(q.due(now))
            q.started('current', now)
            q.finished('current')
            self.assertFalse(q.due(now + 60))
            self.assertTrue(q.due(now + 86400))
            first = lock(Path(tmp) / 'lock')
            self.assertIsNone(lock(Path(tmp) / 'lock'))
            first.close()

    def test_outbox_retries_only_failed_channel_and_reports_recovery(self):
        with tempfile.TemporaryDirectory() as tmp:
            sent = []
            def email(text, event):
                sent.append(('email', text))
            def fail(text, event):
                raise OSError('provider secret that must not be written')
            box = Outbox(tmp, {'email': email, 'wechat': fail})
            box.observe('drift', ['body_drift'], 'drift', now=100)
            self.assertEqual(len(box.flush(now=100)), 1)
            box.observe('drift', ['body_drift'], 'drift', now=101)
            self.assertEqual(len(list(Path(tmp).glob('*.json'))), 2)  # state + one message
            box.senders['wechat'] = lambda text, event: sent.append(('wechat', text))
            self.assertEqual(box.flush(now=1000), [])
            self.assertEqual(sent, [('email', 'drift'), ('wechat', 'drift')])
            box.observe('pass', [], 'recovered', now=1001)
            box.flush(now=1001)
            self.assertEqual(sent[-2:], [('email', 'recovered'), ('wechat', 'recovered')])
            box.observe('pass', [], 'quiet', now=1002)
            box.flush(now=1002)
            self.assertEqual(len(sent), 4)

    def test_missing_channel_stays_pending(self):
        with tempfile.TemporaryDirectory() as tmp:
            box = Outbox(tmp, {'wechat': lambda text, event: None})
            box.observe('unverified', ['login'], 'needs login', now=100)
            self.assertEqual(len(box.flush(now=100)), 1)
            self.assertNotIn('provider secret', ''.join(p.read_text() for p in Path(tmp).glob('*')))


class CaptureTests(unittest.TestCase):
    def compact_capture(self, tmp, limit=16):
        from contextlib import nullcontext
        cap = Capture('socks5h://127.0.0.1:1', SECRET, Path(tmp) / 'evidence', Path(tmp) / 'ca',
                      max_requests=limit)
        cap.serve = lambda: nullcontext('http://127.0.0.1:18080')
        return cap

    def add_capture_request(self, cap, method, body=None, *, response=None, reasoning=()):
        cap.reserve(method)
        finished = threading.Event()
        finished.set()
        request = {'method': method, 'path': '/backend-api/codex/responses', 'body': body or {},
                   'pairs': [('chatgpt-account-id', 'account')], 'evidence': {'stage': cap.stage},
                   'status': 200, 'response': response or {'complete': True},
                   'response_reasoning': set(reasoning), 'capture_finished': finished}
        cap.requests.append(request)

    def populate_compact_primer(self, cap):
        reasoning = ('rs_after', 'opaque')
        for _ in range(4):
            self.add_capture_request(cap, 'GET')
        self.add_capture_request(cap, 'POST', {'tools': [], 'input': []})
        for _ in range(4):
            self.add_capture_request(
                cap, 'POST', {'tools': [], 'input': [{'type': 'compaction_trigger'}]},
                response={'complete': True, 'compaction_output': True})
            self.add_capture_request(
                cap, 'POST', {'tools': [], 'input': [{'type': 'compaction'}]},
                reasoning={reasoning})
        return reasoning

    def populate_compact_resume(self, cap, reasoning):
        for _ in range(3):
            self.add_capture_request(cap, 'GET')
        self.add_capture_request(cap, 'POST', {'tools': [], 'input': [{'type': 'compaction'}]},
                                 reasoning={reasoning})
        self.add_capture_request(
            cap, 'POST', {'tools': [], 'input': [
                {'type': 'compaction'},
                {'type': 'custom_tool_call_output', 'call_id': 'call_1', 'output': 'ok'},
                {'type': 'reasoning', 'id': reasoning[0], 'encrypted_content': reasoning[1]},
            ]})
        self.add_capture_request(cap, 'POST', {'tools': [], 'input': []})

    def test_transport_close_is_recovered_only_after_model_terminal_event(self):
        class Connection:
            def __init__(self, raw=b''):
                self.raw = raw
            def makefile(self, *args, **kwargs):
                return io.BytesIO(self.raw)
            def settimeout(self, _):
                pass
            def sendall(self, _):
                pass
            def close(self):
                pass
            def __enter__(self):
                return self
            def __exit__(self, *args):
                pass
        for event, expected in [('response.completed', True), ('response.created', False)]:
            with self.subTest(event=event), tempfile.TemporaryDirectory() as tmp:
                cap = Capture('socks5h://127.0.0.1:1', SECRET, Path(tmp) / 'out', Path(tmp) / 'ca')
                client = Connection(b'POST /backend-api/codex/responses HTTP/1.1\r\nHost: chatgpt.com\r\nContent-Length: 2\r\n\r\n{}')
                class Context:
                    def wrap_socket(self, *args, **kwargs):
                        return client
                    def set_alpn_protocols(self, _):
                        pass
                class Response:
                    status = 200
                    def __init__(self, _):
                        self.sent = False
                    def begin(self):
                        pass
                    def getheader(self, name, default=''):
                        return 'text/event-stream' if name == 'Content-Type' else default
                    def getheaders(self):
                        return [('Content-Type', 'text/event-stream')]
                    def read1(self, _):
                        if self.sent:
                            raise ssl.SSLEOFError()
                        self.sent = True
                        return ('data: {"type":"' + event + '"}\n\n').encode()
                cap.tls = Context()
                with patch('tools.codex_alignment.capture.socks_connect', return_value=Connection()), \
                     patch('tools.codex_alignment.capture.ssl.create_default_context', return_value=Context()), \
                     patch('tools.codex_alignment.capture.http.client.HTTPResponse', Response):
                    cap.handle(Connection(b'CONNECT chatgpt.com:443 HTTP/1.1\r\n\r\n'))
                self.assertEqual(cap.requests[0].get('response', {}).get('complete', False), expected)
                self.assertEqual(bool(cap.errors), not expected)

    def test_tool_success_requires_reading_the_random_file_sentinel(self):
        def output(text):
            return json.dumps({'type': 'item.completed', 'item': {'type': 'agent_message', 'text': text}}).encode()
        expected = 'ALIGNMENT_random_fixture_value'
        self.assertTrue(native_answer_matches(output(expected + '\n'), expected))
        self.assertFalse(native_answer_matches(output('OK'), expected))
        self.assertFalse(native_answer_matches(output('The tool failed'), expected))

    def test_tool_replay_matches_the_reasoning_returned_by_the_provider(self):
        reasoning = {'type': 'reasoning', 'id': 'rs_present', 'encrypted_content': 'opaque'}
        tool = {'type': 'custom_tool_call_output', 'call_id': 'call_1', 'output': 'ok'}
        first = {'body': {'input': []}, 'response_reasoning': {('rs_present', 'opaque')}}
        resumed = {'body': {'input': [tool, reasoning]}}
        self.assertTrue(reasoning_replay_observed([first, resumed], 'tool'))
        self.assertFalse(reasoning_replay_observed([resumed], 'tool'))
        self.assertFalse(reasoning_replay_observed([first, {'body': {'input': []}}, resumed], 'tool'))
        self.assertFalse(reasoning_replay_observed([first, {'body': {'input': [reasoning]}}], 'tool'))
        for changed in ({'id': ''}, {'encrypted_content': ''}, {'encrypted_content': 'other'}):
            with self.subTest(changed=changed):
                request = {'body': {'input': [tool, {**reasoning, **changed}]}}
                self.assertFalse(reasoning_replay_observed([first, request], 'tool'))

    def test_compact_replay_requires_reasoning_from_a_tool_turn_after_compaction(self):
        reasoning = {'type': 'reasoning', 'id': 'rs_after', 'encrypted_content': 'opaque'}
        tool = {'type': 'custom_tool_call_output', 'call_id': 'call_1', 'output': 'ok'}
        context = {'type': 'compaction', 'id': 'cmp_1', 'encrypted_content': 'summary'}
        compact = {'body': {'input': [{'type': 'compaction_trigger'}]},
                   'response': {'complete': True, 'compaction_output': True}}
        resumed = {'body': {'input': [context]}, 'response_reasoning': {('rs_after', 'opaque')}}
        replay = {'body': {'input': [context, tool, reasoning]}}
        self.assertTrue(reasoning_replay_observed([compact, resumed, replay], 'compact'))
        self.assertFalse(reasoning_replay_observed([resumed, replay], 'compact'))
        self.assertFalse(reasoning_replay_observed([resumed, compact, replay], 'compact'))
        self.assertFalse(reasoning_replay_observed(
            [compact, resumed, {'body': {'input': [context, reasoning]}}], 'compact'))

    def test_missing_reasoning_replay_cannot_silently_pass(self):
        row = {'status': 'pass'}
        apply_reasoning_coverage(row, 'tool', False)
        self.assertEqual(row['request_alignment_status'], 'pass')
        self.assertEqual(row['status'], 'unverified')
        self.assertEqual(row['reason'], 'native_reasoning_id_replay_not_observed')
        self.assertEqual(row['coverage_gaps'], ['reasoning_id_replay_not_observed'])

        observed = {'status': 'pass'}
        apply_reasoning_coverage(observed, 'tool', True)
        self.assertEqual(observed['status'], 'pass')
        self.assertTrue(observed['reasoning_replay_observed'])

        drift = {'status': 'drift'}
        apply_reasoning_coverage(drift, 'tool', False)
        self.assertEqual(drift['request_alignment_status'], 'drift')
        self.assertEqual(drift['status'], 'drift')
        self.assertEqual(drift['reason'], 'native_reasoning_id_replay_not_observed')

    def test_native_replay_does_not_duplicate_content_type_case_variants(self):
        from http.server import BaseHTTPRequestHandler, HTTPServer
        received = []
        class Handler(BaseHTTPRequestHandler):
            def do_POST(self):
                received.extend(self.headers.get_all('Content-Type'))
                self.rfile.read(int(self.headers['Content-Length']))
                body = b'{"output":[{}]}'
                self.send_response(200)
                self.send_header('Content-Type', 'application/json')
                self.send_header('Content-Length', str(len(body)))
                self.end_headers()
                self.wfile.write(body)
            def log_message(self, *args):
                pass
        server = HTTPServer(('127.0.0.1', 0), Handler)
        thread = threading.Thread(target=server.handle_request)
        thread.start()
        try:
            cfg = {'gateway_url': 'http://127.0.0.1:' + str(server.server_port),
                   'gateway_key': 'fake', 'secret': SECRET}
            result = gateway(cfg, 'test', 'basic', int(time.time() + 60), '/v1/responses', {},
                             [('content-type', 'application/json')])
            self.assertTrue(result['complete'])
        finally:
            thread.join(timeout=5)
            server.server_close()
        self.assertEqual(received, ['application/json'])

    def test_global_budget_counts_parallel_attempts_across_captures(self):
        from concurrent.futures import ThreadPoolExecutor
        budget = Budget(7)
        def attempt(_):
            try:
                budget.reserve()
                return True
            except ValueError:
                return False
        with ThreadPoolExecutor(max_workers=8) as pool:
            self.assertEqual(sum(pool.map(attempt, range(100))), 7)
        self.assertEqual(budget.count, 7)

    def test_success_requires_terminal_response_and_rejects_late_error(self):
        def event(value):
            return b'data: ' + json.dumps(value).encode() + b'\n\n'
        good = event({'type': 'response.completed'})
        self.assertTrue(completion(200, 'text/event-stream', good, '/v1/responses')['complete'])
        for body in (b'', event({'type': 'response.created'}), good + event({'type': 'error'}),
                     event({'type': 'response.incomplete'}), b'data: not-json\n\n'):
            self.assertFalse(completion(200, 'text/event-stream', body, '/v1/responses')['complete'])
        self.assertFalse(completion(200, 'text/event-stream', b'data: [DONE]\n\n', '/v1/chat/completions')['complete'])
        chat = event({'choices': [{'finish_reason': 'stop'}]}) + b'data: [DONE]\n\n'
        self.assertTrue(completion(200, 'text/event-stream', chat, '/v1/chat/completions')['complete'])
        self.assertFalse(completion(200, 'application/json', b'{"status":"failed","output":[]}', '/v1/responses')['complete'])
        self.assertTrue(completion(200, '', good, '/backend-api/codex/responses')['complete'])
        import gzip
        self.assertTrue(completion(200, 'text/event-stream', gzip.compress(good), '/v1/responses', 'gzip')['complete'])

    def test_completed_response_collects_reasoning_without_persisting_values(self):
        reasoning = {'type': 'reasoning', 'id': 'rs_private', 'encrypted_content': 'private-ciphertext'}
        events = [
            {'type': 'response.output_item.added', 'item': {**reasoning, 'id': 'rs_added'}},
            {'type': 'response.output_item.done', 'item': reasoning},
            {'type': 'response.completed', 'response': {'output': [reasoning]}},
        ]
        data = b''.join(b'data: ' + json.dumps(event).encode() + b'\n\n' for event in events)
        collected = set()
        report = completion(200, 'text/event-stream', data, '/v1/responses', reasoning_items=collected)
        self.assertTrue(report['complete'])
        self.assertEqual(collected, {('rs_private', 'private-ciphertext')})
        self.assertEqual(report['reasoning_item_count'], 1)
        self.assertNotIn('private', json.dumps(report))

        collected.clear()
        incomplete = data + b'data: {"type":"response.failed"}\n\n'
        report = completion(200, 'text/event-stream', incomplete, '/v1/responses', reasoning_items=collected)
        self.assertFalse(report['complete'])
        self.assertFalse(collected)

    def test_compaction_requires_provider_output_and_subsequent_replay(self):
        requests = [{'body': {'input': [{'type': 'compaction_trigger'}]},
                     'response': {'compaction_output': True}},
                    {'body': {'input': [{'type': 'compaction'}]}}]
        self.assertTrue(compaction_observed(requests))
        self.assertFalse(compaction_observed(requests[:1]))
        requests[0]['response']['compaction_output'] = False
        self.assertFalse(compaction_observed(requests))

    def test_inspected_response_has_explicit_completion_framing(self):
        with tempfile.TemporaryDirectory() as tmp:
            cap = Capture('socks5h://127.0.0.1:1', SECRET, Path(tmp) / 'evidence', Path(tmp) / 'ca')
            client_context = ssl.create_default_context(cafile=str(cap.cert))
            upstream_context = ssl.create_default_context(cafile=str(cap.cert))
            upstream, server = socket.socketpair()
            def serve_upstream():
                with cap.tls.wrap_socket(server, server_side=True) as tls:
                    head = b''
                    while b'\r\n\r\n' not in head:
                        head += tls.recv(4096)
                    body = b'{"models":[]}'
                    tls.sendall(b'HTTP/1.1 200 OK\r\nContent-Type: application/json\r\nContent-Length: ' +
                                str(len(body)).encode() + b'\r\n\r\n' + body)
            thread = threading.Thread(target=serve_upstream, daemon=True)
            thread.start()
            with cap.serve() as url, patch('tools.codex_alignment.capture.socks_connect', return_value=upstream), \
                    patch('tools.codex_alignment.capture.ssl.create_default_context', return_value=upstream_context):
                from urllib.parse import urlsplit
                conn = socket.create_connection(('127.0.0.1', urlsplit(url).port), timeout=5)
                conn.sendall(b'CONNECT chatgpt.com:443 HTTP/1.1\r\n\r\n')
                self.assertIn(b'200', conn.recv(4096))
                with client_context.wrap_socket(conn, server_hostname='chatgpt.com') as tls:
                    tls.sendall(b'GET /backend-api/codex/models HTTP/1.1\r\nHost: chatgpt.com\r\n\r\n')
                    response = http.client.HTTPResponse(tls)
                    response.begin()
                    self.assertTrue(response.chunked)
                    self.assertEqual(response.read(), b'{"models":[]}')
                    response.close()
            thread.join(timeout=5)
            self.assertEqual(cap.errors, [])

    def test_capture_waits_for_completion_evidence_at_shutdown(self):
        import socketserver
        from urllib.parse import urlsplit

        with tempfile.TemporaryDirectory() as tmp:
            cap = Capture('socks5h://127.0.0.1:1', SECRET, Path(tmp) / 'evidence', Path(tmp) / 'ca')
            client_context = ssl.create_default_context(cafile=str(cap.cert))
            upstream, peer = socket.socketpair()
            reading, close_started, context_returned, allow_record, worker_done = (threading.Event() for _ in range(5))
            returned_early = []

            def send_response():
                with cap.tls.wrap_socket(peer, server_side=True) as tls:
                    head = b''
                    while b'\r\n\r\n' not in head:
                        head += tls.recv(4096)
                    body = b'data: {"type":"response.completed"}\n\n'
                    tls.sendall(b'HTTP/1.1 200 OK\r\nContent-Type: text/event-stream\r\nContent-Length: ' +
                                str(len(body)).encode() + b'\r\n\r\n' + body)

            def delayed_completion(*args, **kwargs):
                reading.set()
                allow_record.wait(5)
                return completion(*args, **kwargs)

            original_close = socketserver.ThreadingTCPServer.server_close

            def server_close(server):
                original_close(server)
                close_started.set()

            def release_completion():
                if close_started.wait(5):
                    returned_early.append(context_returned.wait(0.2))
                allow_record.set()

            original_handle = cap.handle

            def handle(connection):
                try:
                    original_handle(connection)
                finally:
                    worker_done.set()

            provider = threading.Thread(target=send_response, daemon=True)
            finisher = threading.Thread(target=release_completion, daemon=True)
            provider.start()
            finisher.start()
            with patch('tools.codex_alignment.capture.socks_connect', return_value=upstream), \
                    patch('tools.codex_alignment.capture.ssl.create_default_context', return_value=client_context), \
                    patch('tools.codex_alignment.capture.completion', side_effect=delayed_completion), \
                    patch.object(cap, 'handle', side_effect=handle), \
                    patch.object(socketserver.ThreadingTCPServer, 'server_close', server_close):
                with cap.serve() as url:
                    conn = socket.create_connection(('127.0.0.1', urlsplit(url).port), timeout=5)
                    conn.sendall(b'CONNECT chatgpt.com:443 HTTP/1.1\r\n\r\n')
                    self.assertIn(b'200', conn.recv(4096))
                    with client_context.wrap_socket(conn, server_hostname='chatgpt.com') as tls:
                        tls.sendall(b'POST /backend-api/codex/responses HTTP/1.1\r\nHost: chatgpt.com\r\n'
                                    b'Content-Length: 2\r\n\r\n{}')
                        self.assertTrue(reading.wait(5))
                context_returned.set()
                finisher.join(timeout=5)
                provider.join(timeout=5)
                self.assertTrue(worker_done.wait(5))
                self.assertEqual(returned_early, [False])
                self.assertTrue(cap.requests[0]['response']['complete'])
                self.assertTrue((cap.output / 'native-001-response.json').is_file())

    def test_hello_parser_excludes_random_and_rejects_truncation(self):
        ctx = ssl.create_default_context()
        ctx.set_alpn_protocols(['http/1.1'])
        incoming, outgoing = ssl.MemoryBIO(), ssl.MemoryBIO()
        client = ctx.wrap_bio(incoming, outgoing, server_side=False, server_hostname='chatgpt.com')
        with self.assertRaises(ssl.SSLWantReadError):
            client.do_handshake()
        raw = outgoing.read()
        hello = parse_hello(raw[5:])
        self.assertEqual(hello['extensions']['16'], ['http/1.1'])
        self.assertNotIn('random', hello)
        for end in (0, 3, 20, len(raw) - 6):
            with self.assertRaises(ValueError):
                parse_hello(raw[5:][:end])

    def test_connect_allowlist_and_socks_failure_never_fall_back(self):
        class Sock:
            def sendall(self, _):
                pass
            def recv(self, _):
                return b'\x05\xff'
            def close(self):
                pass
        with patch('tools.codex_alignment.capture.socket.create_connection', return_value=Sock()) as connect:
            with self.assertRaises(OSError):
                socks_connect('socks5h://127.0.0.1:1080', 'chatgpt.com', 443)
            self.assertEqual(connect.call_count, 1)
        with tempfile.TemporaryDirectory() as tmp:
            cap = Capture('socks5h://127.0.0.1:1', SECRET, Path(tmp) / 'evidence', Path(tmp) / 'ca')
            with cap.serve() as url, patch('tools.codex_alignment.capture.socks_connect') as connect:
                from urllib.parse import urlsplit
                with socket.create_connection(('127.0.0.1', urlsplit(url).port)) as sock:
                    sock.sendall(b'CONNECT evil.invalid:443 HTTP/1.1\r\n\r\n')
                    self.assertEqual(sock.recv(1024), b'')
                self.assertFalse(connect.called)
            self.assertEqual(cap.count, 0)

    def test_budget_is_per_http_request_and_websocket_stays_local(self):
        with tempfile.TemporaryDirectory() as tmp:
            cap = Capture('socks5h://127.0.0.1:1', SECRET, Path(tmp) / 'evidence', Path(tmp) / 'ca', max_requests=1)
            self.assertEqual(cap.reserve(), 1)
            with self.assertRaises(ValueError):
                cap.reserve()
            with cap.serve() as url, patch('tools.codex_alignment.capture.socks_connect') as connect:
                from urllib.parse import urlsplit
                conn = socket.create_connection(('127.0.0.1', urlsplit(url).port))
                conn.sendall(b'CONNECT chatgpt.com:443 HTTP/1.1\r\n\r\n')
                self.assertIn(b'200', conn.recv(4096))
                ctx = ssl.create_default_context(cafile=str(cap.cert))
                with ctx.wrap_socket(conn, server_hostname='chatgpt.com') as tls:
                    tls.sendall(b'GET /backend-api/codex/responses HTTP/1.1\r\nHost: chatgpt.com\r\nUpgrade: websocket\r\n\r\n')
                    self.assertIn(b'426', tls.recv(4096))
                self.assertFalse(connect.called)
            self.assertEqual(cap.websocket_refusals, 1)
            self.assertEqual(cap.errors, [])

    def test_http_parser_rejects_partial_or_ambiguous_inputs(self):
        for raw in (b'POST / HTTP/1.1\r\n', b'POST / HTTP/2\r\n\r\n',
                    b'POST / HTTP/1.1\r\n folded: yes\r\n\r\n'):
            with self.assertRaises(ValueError):
                read_head(io.BytesIO(raw))

    def test_explicit_direct_egress_resolution_and_fail_closed_validation(self):
        self.assertIsNone(resolve_egress({'direct_egress': True, 'proxy_id': None, 'proxy_url': ''}))
        self.assertIsNone(resolve_egress({'direct_egress': True}))
        self.assertEqual(resolve_egress({'proxy_url': 'socks5h://127.0.0.1:1080'}), 'socks5h://127.0.0.1:1080')
        for bad in (
            {'direct_egress': True, 'proxy_id': 1},
            {'direct_egress': True, 'proxy_url': 'socks5h://127.0.0.1:1080'},
            {'direct_egress': False, 'proxy_url': ''},
            {'proxy_url': 'http://127.0.0.1:8080'},
            {},
        ):
            with self.assertRaises(ValueError):
                resolve_egress(bad)
        sentinel = object()
        with patch('tools.codex_alignment.capture.socket.create_connection', return_value=sentinel) as direct, \
                patch('tools.codex_alignment.capture.socks_connect') as socks:
            self.assertIs(connect_upstream(None, 'chatgpt.com', 443, timeout=15), sentinel)
            direct.assert_called_once_with(('chatgpt.com', 443), timeout=15)
            socks.assert_not_called()

    def test_compact_primer_and_resume_each_get_full_budget_then_replay(self):
        with tempfile.TemporaryDirectory() as tmp, tempfile.TemporaryDirectory() as home:
            auth = Path(home, 'auth.json')
            auth.write_text('{}')
            cap = self.compact_capture(tmp)
            calls = []

            def run_command(command, work, env, captured, deadline, expected):
                calls.append(captured.stage)
                captured.answer_verified = True
                if captured.stage == 'primer':
                    reasoning = self.populate_compact_primer(captured)
                    self.primer_reasoning = reasoning
                else:
                    self.populate_compact_resume(captured, self.primer_reasoning)
                return 0

            with patch('tools.codex_alignment.runner._run_native_command', side_effect=run_command):
                code = native(Path('/tmp/codex'), Path(home), 'gpt-6.3-astra', cap, 10, 'compact')

            requests = [request for request in cap.requests if request['method'] == 'POST']
            budget = native_budget_diagnostics(cap, 'compact')
            self.assertEqual(code, 0)
            self.assertEqual(calls, ['primer', 'resume'])
            self.assertEqual(cap.total_count, 19)
            self.assertIsNone(native_failure_reason(cap, 'compact', code, requests))
            self.assertEqual(cap.errors, [])
            self.assertTrue(compaction_observed(requests))
            self.assertTrue(reasoning_replay_observed(requests, 'compact'))
            self.assertEqual(budget['total_limit'], 32)
            self.assertIsNone(budget['first_exhausted_stage'])
            self.assertEqual([(s['stage'], s['used'], s['rejected']) for s in budget['stages']],
                             [('primer', 13, 0), ('resume', 6, 0)])
            self.assertEqual(budget['stages'][0]['methods'], {'GET': 4, 'POST': 9})
            self.assertEqual(budget['stages'][1]['methods'], {'GET': 3, 'POST': 3})

            cfg = {'oauth_account_sha256': hashlib.sha256(b'account').hexdigest(),
                   'secret': SECRET, 'gateway_key': 'synthetic', 'gateway_url': 'http://127.0.0.1:1'}
            with patch('tools.codex_alignment.runner.gateway', return_value={'complete': True,
                                                                              'http_status': 200}) as replay, \
                    patch('tools.codex_alignment.runner.gateway_records',
                          return_value=[{'kind': 'tls', 'data': {'feature': 'matched'}}]), \
                    patch('tools.codex_alignment.runner.compare_replay', return_value={'status': 'pass'}), \
                    patch('tools.codex_alignment.runner.differences', return_value=[]):
                replays, status = replay_native(cfg, 'run', time.time() + 60, Path(tmp), 'compact', requests,
                                                {'feature': 'native'}, 'standard')
            self.assertEqual(len(replays), len(requests))
            self.assertEqual(replay.call_count, len(requests))
            self.assertEqual(status, 'pass')

    def test_primer_budget_exhaustion_blocks_resume_and_names_stage(self):
        with tempfile.TemporaryDirectory() as tmp, tempfile.TemporaryDirectory() as home:
            Path(home, 'auth.json').write_text('{}')
            cap = self.compact_capture(tmp)
            calls = []

            def run_command(command, work, env, captured, deadline, expected):
                calls.append(captured.stage)
                for _ in range(16):
                    self.add_capture_request(captured, 'GET')
                with self.assertRaises(ValueError):
                    captured.reserve('GET')
                captured.errors.append('native_request_budget_exhausted')
                captured.answer_verified = False
                return 1

            with patch('tools.codex_alignment.runner._run_native_command', side_effect=run_command):
                code = native(Path('/tmp/codex'), Path(home), 'gpt-6.3-astra', cap, 10, 'compact')

            requests = [request for request in cap.requests if request['method'] == 'POST']
            budget = native_budget_diagnostics(cap, 'compact')
            self.assertEqual(code, 1)
            self.assertEqual(calls, ['primer'])
            self.assertEqual(native_failure_reason(cap, 'compact', code, requests),
                             'native_request_budget_exhausted:primer')
            self.assertEqual(budget['first_exhausted_stage'], 'primer')
            self.assertEqual([(s['started'], s['used'], s['rejected']) for s in budget['stages']],
                             [(True, 16, 1), (False, 0, 0)])

    def test_primer_decode_barrier_cannot_consume_resume_budget_or_start_resume(self):
        with tempfile.TemporaryDirectory() as tmp, tempfile.TemporaryDirectory() as home:
            Path(home, 'auth.json').write_text('{}')
            cap = Capture('socks5h://127.0.0.1:1', SECRET, Path(tmp) / 'evidence', Path(tmp) / 'ca',
                          max_requests=1)
            calls, client_errors = [], []
            decode_entered, release_decode, resume_started = (threading.Event() for _ in range(3))

            def blocked_decode(headers, raw):
                decode_entered.set()
                if not release_decode.wait(5):
                    raise TimeoutError('decode_barrier_timeout')
                return decode_body(headers, raw)

            def blocked_client(proxy):
                try:
                    from urllib.parse import urlsplit
                    target = urlsplit(proxy)
                    with socket.create_connection((target.hostname, target.port), timeout=5) as raw:
                        raw.sendall(b'CONNECT chatgpt.com:443 HTTP/1.1\r\n\r\n')
                        head = bytearray()
                        while b'\r\n\r\n' not in head:
                            piece = raw.recv(4096)
                            if not piece:
                                raise OSError('capture_proxy_closed')
                            head.extend(piece)
                        ctx = ssl.create_default_context(cafile=str(cap.cert))
                        with ctx.wrap_socket(raw, server_hostname='chatgpt.com') as tls:
                            body = json.dumps({'tools': [], 'input': [{'type': 'compaction'}]}).encode()
                            tls.sendall(
                                b'POST /backend-api/codex/responses HTTP/1.1\r\n'
                                b'Host: chatgpt.com\r\nContent-Type: application/json\r\n'
                                b'Content-Length: ' + str(len(body)).encode() + b'\r\n\r\n' + body
                            )
                            tls.settimeout(5)
                            try:
                                tls.recv(1)
                            except (OSError, ssl.SSLError):
                                pass
                except Exception as exc:
                    client_errors.append(exc)

            client_thread, unblock_thread = None, None

            def run_command(command, work, env, captured, deadline, expected):
                nonlocal client_thread, unblock_thread
                calls.append(captured.stage)
                if captured.stage == 'resume':
                    resume_started.set()
                    release_decode.set()
                    return 0
                self.add_capture_request(
                    captured, 'POST', {'tools': [], 'input': [{'type': 'compaction_trigger'}]},
                    response={'complete': True, 'compaction_output': True})
                finished = threading.Event()
                finished.set()
                with captured.lock:
                    captured.requests.append({
                        'method': 'POST', 'path': '/backend-api/codex/responses', 'stage': 'primer',
                        'body': {'tools': [], 'input': [{'type': 'compaction'}]}, 'pairs': [],
                        'evidence': {'stage': 'primer'}, 'status': 200,
                        'response': {'complete': True}, 'response_reasoning': set(),
                        'capture_finished': finished})
                client_thread = threading.Thread(target=blocked_client, args=(env['HTTPS_PROXY'],))
                client_thread.start()
                self.assertTrue(decode_entered.wait(5))
                captured.answer_verified = True

                def unblock():
                    if not captured.handler_drain_started.wait(5):
                        resume_started.wait(5)
                    release_decode.set()

                unblock_thread = threading.Thread(target=unblock)
                unblock_thread.start()
                return 0

            with patch('tools.codex_alignment.capture.decode_body', side_effect=blocked_decode), \
                    patch('tools.codex_alignment.capture.connect_upstream') as upstream, \
                    patch('tools.codex_alignment.runner._run_native_command', side_effect=run_command):
                code = native(Path('/tmp/codex'), Path(home), 'gpt-6.3-astra', cap, 10, 'compact')

            if unblock_thread is not None:
                unblock_thread.join(timeout=5)
            if client_thread is not None:
                client_thread.join(timeout=5)
            self.assertFalse(client_thread.is_alive() if client_thread is not None else True)
            self.assertEqual(client_errors, [])
            self.assertEqual(code, 0)
            self.assertEqual(calls, ['primer'])
            self.assertFalse(resume_started.is_set())
            self.assertTrue(cap.handler_drain_started.is_set())
            self.assertEqual(cap.stage, 'primer')
            self.assertEqual(cap.errors, ['native_request_budget_exhausted'])
            self.assertEqual(cap.active_handlers, 0)
            upstream.assert_not_called()
            budget = native_budget_diagnostics(cap, 'compact')
            self.assertEqual(budget['first_exhausted_stage'], 'primer')
            self.assertEqual([(s['stage'], s['started'], s['used'], s['rejected']) for s in budget['stages']],
                             [('primer', True, 1, 1), ('resume', False, 0, 0)])

    def test_runner_missing_compact_reasoning_is_unverified_without_gateway_replay(self):
        class FixedDateTime(datetime.datetime):
            @classmethod
            def now(cls, tz=None):
                return cls(2026, 12, 12, 12, 0, 0, tzinfo=tz)

        with tempfile.TemporaryDirectory() as tmp, tempfile.TemporaryDirectory() as native_home:
            root = Path(tmp)
            Path(native_home, 'auth.json').write_text('{}')
            account_sha = hashlib.sha256(b'account').hexdigest()
            snapshot = {'at': time.time(), 'running': True, 'oauth': True, 'account_available': True,
                        'health_ok': True, 'account_id': 'account', 'proxy_id': None,
                        'oauth_account_sha256': account_sha}
            snapshot_path = root / 'snapshot.json'
            snapshot_path.write_text(json.dumps(snapshot))
            (root / 'last-release.json').write_text(json.dumps(
                {'version': 'rust-v0.177.3', 'run': 'previous'}))
            cfg = {
                'state_dir': str(root), 'approved_version': '0.177.3',
                'snapshot_file': str(snapshot_path), 'repository': 'BAIMOoo/sub2api',
                'secret': SECRET, 'gateway_key': 'synthetic', 'gateway_url': 'http://127.0.0.1:1',
                'observer_output': str(root / 'observer'), 'account_id': 'account',
                'direct_egress': True, 'oauth_account_sha256': account_sha,
                'models': {'standard': 'gpt-6.3-astra'}, 'native_home': native_home,
                'watchdog_seconds': 300, 'native_run_max_requests': 64,
                'max_evidence_bytes': 10 << 20, 'unavailable_modes': {},
            }
            release_info = {'tag_name': 'rust-v0.177.3', 'id': 1}
            native_calls, gateway_calls = [], []

            def fake_native(binary, home, model, capture, timeout, scenario='basic', **kwargs):
                if capture.hello_only:
                    native_calls.append('tls')
                    capture.hellos.append({'feature': 'native'})
                    return 0
                native_calls.append(scenario)
                capture.answer_verified = True
                if scenario == 'basic':
                    capture.begin_stage('single')
                    self.add_capture_request(capture, 'POST', {'tools': [], 'input': []})
                elif scenario == 'compact':
                    capture.begin_stage('primer')
                    self.add_capture_request(
                        capture, 'POST', {'tools': [], 'input': [{'type': 'compaction_trigger'}]},
                        response={'complete': True, 'compaction_output': True})
                    capture.begin_stage('resume', reset=True)
                    self.add_capture_request(
                        capture, 'POST', {'tools': [], 'input': [{'type': 'compaction'}]})
                return 0

            def fake_install(directory, info, target='x86_64-unknown-linux-musl', component='codex'):
                version = info['tag_name'].removeprefix('rust-v')
                return Path(directory) / version / component, {'version': version}

            def fake_gateway(cfg_arg, run, sample, expires, path, body, pairs=()):
                gateway_calls.append((sample, path))
                return {'complete': True, 'http_status': 200}

            def fake_records(cfg_arg, run, sample):
                return [{'kind': 'tls', 'data': {'feature': 'matched'}},
                        {'kind': 'http', 'data': {'path': '/backend-api/codex/responses'}}]

            with patch('tools.codex_alignment.runner.retain'), \
                    patch('tools.codex_alignment.runner.repository_state',
                          return_value={'conclusion': 'success'}), \
                    patch('tools.codex_alignment.runner.release', return_value=release_info), \
                    patch('tools.codex_alignment.runner.install', side_effect=fake_install), \
                    patch('tools.codex_alignment.runner.prune_binaries'), \
                    patch('tools.codex_alignment.runner.native', side_effect=fake_native), \
                    patch('tools.codex_alignment.runner.Runner.compatibility', return_value=None), \
                    patch('tools.codex_alignment.runner.gateway', side_effect=fake_gateway), \
                    patch('tools.codex_alignment.runner.gateway_records', side_effect=fake_records), \
                    patch('tools.codex_alignment.runner.compare_replay', return_value={'status': 'pass'}), \
                    patch('tools.codex_alignment.runner.differences', return_value=[]), \
                    patch('tools.codex_alignment.runner.datetime.datetime', FixedDateTime):
                report = Runner(cfg).run('scheduled', 1)

            run_dir = next((root / 'runs').iterdir())
            written = json.loads((run_dir / 'report.json').read_text())
            self.assertEqual(written, report)
            self.assertEqual(report['status'], 'unverified')
            self.assertEqual(native_calls, ['tls', 'basic', 'compact'])
            basic_name = 'v0_177_3-standard-basic'
            compact_name = 'v0_177_3-standard-compact'
            self.assertEqual(gateway_calls, [(basic_name + '-0', '/v1/responses')])
            compact = next(row for row in report['scenarios'] if row['name'] == compact_name)
            self.assertEqual(compact['status'], 'unverified')
            self.assertEqual(compact['request_alignment_status'], 'unverified')
            self.assertEqual(compact['reason'], 'native_reasoning_id_replay_not_observed')
            self.assertEqual(compact['coverage_gaps'], ['reasoning_id_replay_not_observed'])
            self.assertFalse(compact['reasoning_replay_observed'])
            self.assertEqual(compact['replays'], [])
            self.assertIn(compact_name + ':native_reasoning_id_replay_not_observed', report['findings'])
            self.assertEqual(json.loads((root / 'latest.json').read_text()), report)

    def test_resume_budget_exhaustion_is_classified_after_successful_primer(self):
        with tempfile.TemporaryDirectory() as tmp, tempfile.TemporaryDirectory() as home:
            Path(home, 'auth.json').write_text('{}')
            cap = self.compact_capture(tmp)
            calls = []

            def run_command(command, work, env, captured, deadline, expected):
                calls.append(captured.stage)
                captured.answer_verified = True
                if captured.stage == 'primer':
                    self.populate_compact_primer(captured)
                    return 0
                for _ in range(16):
                    self.add_capture_request(captured, 'GET')
                with self.assertRaises(ValueError):
                    captured.reserve('GET')
                captured.errors.append('native_request_budget_exhausted')
                captured.answer_verified = False
                return 1

            with patch('tools.codex_alignment.runner._run_native_command', side_effect=run_command):
                code = native(Path('/tmp/codex'), Path(home), 'gpt-6.3-astra', cap, 10, 'compact')

            requests = [request for request in cap.requests if request['method'] == 'POST']
            budget = native_budget_diagnostics(cap, 'compact')
            self.assertEqual(code, 1)
            self.assertEqual(calls, ['primer', 'resume'])
            self.assertEqual(native_failure_reason(cap, 'compact', code, requests),
                             'native_request_budget_exhausted:resume')
            self.assertEqual(budget['first_exhausted_stage'], 'resume')
            self.assertEqual([(s['used'], s['rejected']) for s in budget['stages']],
                             [(13, 0), (16, 1)])
            self.assertEqual(budget['total_limit'], 32)

    def test_native_closes_stdin_with_devnull(self):
        import subprocess
        from contextlib import contextmanager

        class FakeCapture:
            hello_only = False
            cert = Path('/tmp/fake-ca.pem')
            hellos = []

            @contextmanager
            def serve(self):
                yield 'http://127.0.0.1:18080'

        class FakeProc:
            pid = 99999
            returncode = 0
            stdout = io.BytesIO(b'{"type":"item.completed","item":{"type":"agent_message","text":"OK"}}\n')
            stderr = io.BytesIO(b'')

            def poll(self):
                return 0

        with tempfile.TemporaryDirectory() as home, \
                patch('tools.codex_alignment.runner.subprocess.Popen', return_value=FakeProc()) as popen:
            cap = FakeCapture()
            code = native(Path('/tmp/codex'), Path(home), 'gpt-6.2-astra', cap, 10,
                          reasoning_effort='max', reasoning_summary='auto')
            self.assertEqual(code, 0)
            self.assertTrue(cap.answer_verified)
            self.assertEqual(popen.call_args.kwargs.get('stdin'), subprocess.DEVNULL)
            self.assertIn('model_reasoning_effort="max"', popen.call_args.args[0])
            self.assertIn('model_reasoning_summary="auto"', popen.call_args.args[0])

    def test_native_compact_resumes_the_same_disposable_session(self):
        from contextlib import nullcontext
        from types import SimpleNamespace

        capture = SimpleNamespace(
            serve=lambda: nullcontext('http://127.0.0.1:18080'),
            hello_only=False, cert=Path('/tmp/fake-ca.pem'), answer_verified=True,
            requests=[{'method': 'POST', 'body': {'input': [{'type': 'compaction_trigger'}]},
                       'response': {'compaction_output': True}},
                      {'method': 'POST', 'body': {'input': [{'type': 'compaction'}]}}],
        )
        with tempfile.TemporaryDirectory() as home:
            auth = Path(home, 'auth.json')
            auth.write_text('{}')
            workspaces, homes, prompts = [], [], []

            def run_command(command, work, env, cap, deadline, expected):
                workspace = Path(work)
                codex_home = Path(env['CODEX_HOME'])
                self.assertNotEqual(codex_home, Path(home))
                self.assertEqual((codex_home / 'auth.json').readlink(), auth)
                self.assertIn('model_reasoning_effort="max"', command)
                self.assertNotIn('--ephemeral', command)
                workspaces.append(workspace)
                homes.append(codex_home)
                prompts.append(command)
                return 0

            with patch('tools.codex_alignment.runner._run_native_command', side_effect=run_command):
                self.assertEqual(native(Path('/tmp/codex'), Path(home), 'gpt-6.2-astra', capture, 10,
                                        'compact', reasoning_effort='max', reasoning_summary='auto'), 0)
            self.assertEqual(len(prompts), 2)
            self.assertEqual(workspaces[0], workspaces[1])
            self.assertEqual(homes[0], homes[1])
            self.assertIn('model_auto_compact_token_limit=1', prompts[0])
            self.assertIn('primer.txt', prompts[0][-1])
            self.assertEqual(prompts[1][-3:-1], ['resume', '--last'])
            self.assertIn('7, 11, and 13', prompts[1][-1])
            self.assertNotIn('model_auto_compact_token_limit=1', prompts[1])
            self.assertFalse(homes[0].exists())

    def test_repository_state_handles_version_only_skip_ci_and_fails_closed_otherwise(self):
        runs = {'workflow_runs': [
            {'id': 100, 'head_sha': 'parent_sha', 'event': 'push', 'status': 'completed', 'conclusion': 'success'},
        ]}

        def fake_gh(commit_obj):
            def _fetch(path):
                if path.endswith('/commits/main'):
                    return commit_obj
                return runs
            return _fetch

        version_sync = {
            'sha': 'sync_sha',
            'commit': {'message': 'chore: sync VERSION to 0.2.27 [skip ci]'},
            'parents': [{'sha': 'parent_sha'}],
            'files': [{'filename': 'backend/cmd/server/VERSION'}],
        }
        with patch('tools.codex_alignment.runner.github', side_effect=fake_gh(version_sync)):
            state = repository_state('BAIMOoo/sub2api')
            self.assertEqual(state['head'], 'sync_sha')
            self.assertEqual(state['checked_sha'], 'parent_sha')
            self.assertTrue(state['version_sync_skip_ci'])
            self.assertEqual(state['conclusion'], 'success')
            self.assertEqual(state['run_id'], 100)

        # Any non-VERSION file or merge commit must fail closed even with [skip ci].
        for unsafe in (
            {
                'sha': 'code_skip_sha',
                'commit': {'message': 'chore: sync VERSION to 0.2.27 [skip ci]'},
                'parents': [{'sha': 'parent_sha'}],
                'files': [{'filename': 'backend/cmd/server/VERSION'}, {'filename': 'backend/go.mod'}],
            },
            {
                'sha': 'merge_skip_sha',
                'commit': {'message': 'chore: sync VERSION to 0.2.27 [skip ci]'},
                'parents': [{'sha': 'parent_sha'}, {'sha': 'other_sha'}],
                'files': [{'filename': 'backend/cmd/server/VERSION'}],
            },
            {
                'sha': 'empty_files_sha',
                'commit': {'message': 'chore: sync VERSION to 0.2.27 [skip ci]'},
                'parents': [{'sha': 'parent_sha'}],
                'files': [],
            },
            {
                'sha': 'other_msg_sha',
                'commit': {'message': 'fix: quick tweak [skip ci]'},
                'parents': [{'sha': 'parent_sha'}],
                'files': [{'filename': 'backend/cmd/server/VERSION'}],
            },
        ):
            with patch('tools.codex_alignment.runner.github', side_effect=fake_gh(unsafe)):
                state = repository_state('BAIMOoo/sub2api')
                self.assertEqual(state['status'], 'missing', unsafe['sha'])
                self.assertIsNone(state['conclusion'], unsafe['sha'])
                self.assertNotIn('version_sync_skip_ci', state)


class KeeperOverlayTests(unittest.TestCase):
    def setup_adapter(self):
        actual = {'Id': 'new-id', 'Image': 'new-image', 'Config': {'Env': [
            'SERVER_HOST=127.0.0.1', 'SERVER_PORT=8083', 'MIGRATION_RUNTIME_ADDR=127.0.0.1:18093']},
            'HostConfig': {'RestartPolicy': {'Name': 'no'}}, 'Mounts': [],
            'State': {'Status': 'running'}}
        receipt = {'app': {'container_id': 'new-id', 'image_id': 'new-image',
                           'config_sha256': digest(actual['Config']),
                           'host_config_sha256': digest(actual['HostConfig']), 'mounts_sha256': digest([]),
                           'rootfs_diffids': ['layer']}}
        class Base:
            def inspect(self, kind):
                return 'original-' + kind
            def docker_json(self, kind, identity):
                return actual if kind == 'container' else {'RootFS': {'Layers': ['layer']}}
        class RPC:
            sha = staticmethod(digest)
        return adapter(Base, RPC, receipt)(), actual

    def test_data_services_keep_original_checks_and_app_is_exactly_pinned(self):
        backend, actual = self.setup_adapter()
        self.assertEqual(backend.inspect('pg'), 'original-pg')
        self.assertEqual(backend.inspect('redis'), 'original-redis')
        self.assertEqual(backend.inspect('app')['Id'], 'new-id')
        actual['HostConfig']['RestartPolicy']['Name'] = 'always'
        with self.assertRaises(ValueError):
            backend.inspect('app')

    def test_unknown_or_oom_application_state_is_not_adopted(self):
        backend, actual = self.setup_adapter()
        actual['State']['OOMKilled'] = True
        with self.assertRaises(ValueError):
            backend.inspect('app')
        actual['State'] = {'Status': 'created'}
        with self.assertRaises(ValueError):
            backend.inspect('app')


if __name__ == '__main__':
    unittest.main()
