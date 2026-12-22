"""Never persist arbitrary wire strings; retain all fields for drift detection."""
import base64
import copy
import hashlib
import hmac
import json
import os
from pathlib import Path
import re
import tempfile
import time

MAX_BODY = 2 << 20
PUBLIC_HEADERS = {'content-encoding', 'content-type', 'content-length', 'host',
                  'version', 'originator', 'x-openai-internal-codex-responses-lite', 'accept',
                  'x-codex-exclude-stream-fields', 'x-codex-exclude'}
SECRET_HEADERS = {'authorization', 'cookie', 'chatgpt-account-id', 'proxy-authorization'}
PUBLIC_INPUT_ITEM_TYPES = {
    'additional_tools', 'assistant', 'compaction', 'compaction_summary',
    'compaction_trigger', 'custom_tool_call', 'custom_tool_call_output',
    'developer', 'function_call', 'function_call_output', 'image_generation_call',
    'item_reference', 'local_shell_call', 'local_shell_call_output', 'mcp_tool_call',
    'mcp_tool_call_output', 'message', 'reasoning', 'tool_call',
    'tool_search_call', 'tool_search_output', 'user', 'web_search_call',
}
CODEX_USER_AGENT_RE = re.compile(
    r'^([A-Za-z0-9_.-]+/[0-9]+\.[0-9]+\.[0-9]+(?:-[A-Za-z0-9.]+)?) '
    r'\(([^();]+); ([A-Za-z0-9_.-]+)\) '
    r'([^()]+ \([A-Za-z0-9_.-]+; [0-9]+\.[0-9]+\.[0-9]+(?:-[A-Za-z0-9.]+)?\))$'
)
SAFE_LINUX_OS_RE = re.compile(r'^[A-Za-z0-9 ._+!-]+$')
LINUX_OS_PREFIXES = (
    'linux', 'alpine', 'ubuntu', 'debian', 'fedora', 'centos', 'red hat', 'rhel',
    'rocky', 'almalinux', 'arch', 'opensuse', 'suse', 'amazon linux', 'oracle linux',
    'nixos', 'gentoo', 'void', 'manjaro', 'mint', 'pop!_os', 'kali', 'raspbian',
)


def is_linux_os_name(os_name):
    trimmed = os_name.strip()
    if not trimmed or len(trimmed) > 64 or not SAFE_LINUX_OS_RE.fullmatch(trimmed):
        return False
    lower = trimmed.lower()
    return any(lower == p or lower.startswith(p + ' ') or lower.startswith(p + '/') for p in LINUX_OS_PREFIXES)


def user_agent_contract(value):
    """Normalize only Linux distro/version inside an official Codex User-Agent."""
    match = CODEX_USER_AGENT_RE.fullmatch((value or '').strip())
    if not match or not is_linux_os_name(match.group(2)):
        return ''
    return '%s (<linux-os>; %s) %s' % (match.group(1), match.group(3), match.group(4))


def canonical(value):
    return json.dumps(value, ensure_ascii=False, sort_keys=True, separators=(',', ':')).encode()


def digest(value):
    return hashlib.sha256(canonical(value)).hexdigest()


def atomic_json(path, value, *, owner=None):
    path = Path(path)
    path.parent.mkdir(parents=True, exist_ok=True, mode=0o700)
    fd, tmp = tempfile.mkstemp(prefix='.pending-', dir=path.parent)
    try:
        with os.fdopen(fd, 'wb') as f:
            f.write(canonical(value))
            f.flush()
            if owner is not None:
                os.fchown(f.fileno(), *owner)
            os.fsync(f.fileno())
        os.replace(tmp, path)
        parent_fd = os.open(path.parent, os.O_RDONLY)
        try:
            os.fsync(parent_fd)
        finally:
            os.close(parent_fd)
    finally:
        if os.path.exists(tmp):
            os.unlink(tmp)


def opaque(secret, value):
    raw = value.encode()
    return {'$hmac': hmac.new(secret.encode(), raw, hashlib.sha256).hexdigest(), 'bytes': len(raw)}


def sanitize(secret, value):
    if isinstance(value, str):
        return opaque(secret, value)
    if isinstance(value, list):
        return [sanitize(secret, v) for v in value]
    if isinstance(value, dict):
        result = {}
        for k, v in value.items():
            lower = k.lower()
            redact = lower in {'authorization', 'cookie', 'password'} or (
                'token' in lower and lower not in {'max_output_tokens', 'max_completion_tokens',
                                                  'input_tokens', 'output_tokens'})
            result[k] = '<redacted>' if redact else sanitize(secret, v)
        return result
    return value


def decode_body(headers, raw):
    encoding = dict((k.lower(), v) for k, v in headers).get('content-encoding', '')
    if encoding == 'zstd':
        import zstandard
        # Streaming decoder handles frames without a content-size declaration.
        import io
        with zstandard.ZstdDecompressor(max_window_size=16 << 20).stream_reader(io.BytesIO(raw)) as r:
            raw = r.read(MAX_BODY + 1)
    elif encoding:
        raise ValueError('unsupported_content_encoding')
    if len(raw) > MAX_BODY:
        raise ValueError('body_too_large')
    return json.loads(raw) if raw else None


def input_structure(body):
    """Expose only safe structural fields needed to explain a body difference."""
    if not isinstance(body, dict) or not isinstance(body.get('input'), list):
        return []
    result = []
    for index, item in enumerate(body['input']):
        row = {
            'index': index,
            'type': 'other',
            'fields': [],
        }
        if isinstance(item, dict):
            item_type = item.get('type')
            row.update({
                'type': item_type if isinstance(item_type, str) and item_type in PUBLIC_INPUT_ITEM_TYPES else 'other',
                'fields': sorted(item),
            })
        result.append(row)
    return result


def _turn_metadata_installation_id(raw):
    if not isinstance(raw, str) or not raw.strip():
        return None
    try:
        parsed = json.loads(raw)
    except ValueError:
        return None
    if not isinstance(parsed, dict):
        return None
    value = parsed.get('installation_id')
    return value if isinstance(value, str) and value else None


def _parse_version_tuple(version):
    if not isinstance(version, str):
        return None
    match = re.fullmatch(r'([0-9]+)\.([0-9]+)\.([0-9]+)(?:-[A-Za-z0-9.]+)?', version.strip())
    if not match:
        return None
    return tuple(int(part) for part in match.groups())


def http_evidence(secret, method, path, pairs, body, wire_size, source):
    headers = {}
    plain = {k.lower(): v.strip() for k, v in pairs}
    for k, v in plain.items():
        headers[k] = '<redacted>' if k in SECRET_HEADERS else v if k in PUBLIC_HEADERS else opaque(secret, v)
    checks = {}
    formats = {}
    install_header = plain.get('x-codex-installation-id', '')
    has_header_turn = 'x-codex-turn-metadata' in plain
    turn_meta_header = plain.get('x-codex-turn-metadata', '')
    if isinstance(body, dict):
        cache = body.get('prompt_cache_key')
        checks['session_matches_cache'] = bool(cache) and plain.get('session-id') == cache
        meta = body.get('client_metadata')
        has_meta = isinstance(meta, dict)
        if has_meta:
            if 'originator' in meta:
                checks['metadata_originator_matches'] = meta['originator'] == plain.get('originator') == 'codex_exec'
            checks['metadata_session_matches'] = bool(cache) and meta.get('session_id') == cache
            checks['metadata_thread_matches'] = meta.get('thread_id') == plain.get('thread-id')
            checks['window_matches'] = meta.get('x-codex-window-id') == plain.get('x-codex-window-id')
        if install_header:
            checks['metadata_installation_matches'] = has_meta and meta.get('x-codex-installation-id') == install_header
            has_body_turn = has_meta and 'x-codex-turn-metadata' in meta
            header_ok = None
            body_ok = None
            if has_header_turn:
                header_ok = _turn_metadata_installation_id(turn_meta_header) == install_header
                checks['header_turn_metadata_installation_matches'] = header_ok
            if has_body_turn:
                body_ok = _turn_metadata_installation_id(meta.get('x-codex-turn-metadata')) == install_header
                checks['body_turn_metadata_installation_matches'] = body_ok
            if header_ok is not None or body_ok is not None:
                checks['turn_metadata_installation_matches'] = (header_ok is not False) and (body_ok is not False)
    for key in ('session-id', 'thread-id', 'x-codex-window-id', 'x-codex-installation-id'):
        if key in plain and plain[key]:
            formats[key] = identity_format(plain[key])
    evidence = {'method': method, 'path': path, 'header_order': [k for k, _ in pairs],
                'headers': headers, 'wire_body_bytes': wire_size, 'body': sanitize(secret, body),
                'body_structure': input_structure(body),
                'identity_checks': checks, 'identity_formats': formats, 'evidence': source,
                'cold_connection': True}
    ua_contract = user_agent_contract(plain.get('user-agent', ''))
    if ua_contract:
        evidence['user_agent_contract'] = ua_contract
    return evidence


def identity_format(value):
    if re.fullmatch(r'[0-9a-f]{8}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{4}-[0-9a-f]{12}', value):
        return 'uuid'
    if re.fullmatch(r'[0-9a-f]{32}', value):
        return 'hex32'
    return 'other:' + str(len(value.encode()))


def ticket(secret, run, sample, expires):
    for value in (run, sample):
        if not re.fullmatch('[A-Za-z0-9_-]{1,80}', value):
            raise ValueError('invalid_ticket_id')
    encoded = base64.urlsafe_b64encode(canonical({'run': run, 'sample': sample, 'expires': expires})).rstrip(b'=')
    return encoded.decode() + '.' + hmac.new(secret.encode(), encoded, hashlib.sha256).hexdigest()


def difference_records(a, b, path='$', segments=()):
    """Return safe path metadata without persisting compared values."""
    if type(a) is not type(b):
        return [{'path': path + ':type', 'segments': segments, 'change_type': 'type'}]
    if isinstance(a, dict):
        out = [{
            'path': path + '.' + k + ':missing',
            'segments': segments + (k,),
            'change_type': 'missing',
            'native_present': k in a,
            'gateway_present': k in b,
        } for k in sorted(a.keys() ^ b.keys())]
        for k in sorted(a.keys() & b.keys()):
            out.extend(difference_records(a[k], b[k], path + '.' + k, segments + (k,)))
        return out
    if isinstance(a, list):
        if path == '$.input' and len(a) != len(b):
            return [{
                'path': path + ':length',
                'segments': segments,
                'change_type': 'length',
                'native_length': len(a),
                'gateway_length': len(b),
            }]
        out = ([{'path': path + ':length', 'segments': segments, 'change_type': 'length'}]
               if len(a) != len(b) else [])
        for i, (x, y) in enumerate(zip(a, b)):
            out.extend(difference_records(x, y, path + '[' + str(i) + ']', segments + (i,)))
        return out
    return [] if a == b else [{'path': path + ':value', 'segments': segments, 'change_type': 'value'}]


def differences(a, b, path='$'):
    """Report paths only: even unexpected scalar values cannot leak into alerts."""
    return [record['path'] for record in difference_records(a, b, path)]


def json_pointer(segments):
    return ''.join('/' + str(segment).replace('~', '~0').replace('/', '~1')
                   for segment in segments)


def body_difference_details(native, gateway, records):
    """Attach safe item type and presence details to input-level diff paths."""
    def by_index(evidence):
        return {item['index']: item for item in evidence.get('body_structure', [])
                if isinstance(item, dict) and isinstance(item.get('index'), int)}
    native_items, gateway_items = by_index(native), by_index(gateway)
    details = []
    for record in records:
        segments = record.get('segments', ())
        if record.get('change_type') == 'length' and segments == ('input',):
            details.append({
                'path': record['path'],
                'json_pointer': '/input',
                'item_type': 'input',
                'field': 'length',
                'native_present': True,
                'gateway_present': True,
                'native_length': record['native_length'],
                'gateway_length': record['gateway_length'],
            })
            continue
        if (len(segments) < 3 or segments[0] != 'input'
                or not isinstance(segments[1], int)):
            continue
        index, field = segments[1], str(segments[2])
        native_item, gateway_item = native_items.get(index), gateway_items.get(index)
        item_type = (native_item or gateway_item or {}).get('type', 'other')
        if record.get('change_type') == 'missing':
            native_present = record.get('native_present', False)
            gateway_present = record.get('gateway_present', False)
        else:
            native_present = field in (native_item or {}).get('fields', [])
            gateway_present = field in (gateway_item or {}).get('fields', [])
        pointer_segments = (
            segments[:-1] if segments and segments[-1] in {'$hmac', 'bytes'} else segments
        )
        details.append({
            'path': record['path'],
            'json_pointer': json_pointer(pointer_segments),
            'item_index': index,
            'item_type': item_type,
            'field': field,
            'native_present': native_present,
            'gateway_present': gateway_present,
        })
    return details


def normalized_body(body):
    value = copy.deepcopy(body)
    if not isinstance(value, dict):
        return value
    # Only the documented per-account session rewrite is ignored. The caller
    # must independently require identity_checks and identity_formats.
    if 'prompt_cache_key' in value:
        value['prompt_cache_key'] = '<scoped-session>'
    meta = value.get('client_metadata')
    if isinstance(meta, dict):
        for k in ('session_id', 'thread_id', 'x-codex-window-id'):
            if k in meta:
                meta[k] = '<scoped-session>'
    return value


def compare_replay(native, gateway):
    if not native or not gateway:
        return {'status': 'unverified', 'reason': 'missing_http_evidence'}
    body_records = difference_records(normalized_body(native['body']), normalized_body(gateway['body']))
    body = [record['path'] for record in body_records]
    native_headers = native.get('headers') if isinstance(native.get('headers'), dict) else {}
    gateway_headers = gateway.get('headers') if isinstance(gateway.get('headers'), dict) else {}
    native_body = native.get('body') if isinstance(native.get('body'), dict) else {}
    gateway_body = gateway.get('body') if isinstance(gateway.get('body'), dict) else {}
    native_meta = native_body.get('client_metadata') if isinstance(native_body.get('client_metadata'), dict) else {}
    gateway_meta = gateway_body.get('client_metadata') if isinstance(gateway_body.get('client_metadata'), dict) else {}
    native_checks = native.get('identity_checks') if isinstance(native.get('identity_checks'), dict) else {}
    gateway_checks = gateway.get('identity_checks') if isinstance(gateway.get('identity_checks'), dict) else {}
    native_formats = native.get('identity_formats') if isinstance(native.get('identity_formats'), dict) else {}
    gateway_formats = gateway.get('identity_formats') if isinstance(gateway.get('identity_formats'), dict) else {}

    identity = [k for k, v in gateway_checks.items() if v is not True]
    for k, v in native_checks.items():
        if v is not True:
            identity.append('native:' + k)
    missing_evidence = []

    version_0177_plus = any(
        (ver := _parse_version_tuple(h.get('version'))) is not None and ver >= (0, 177, 0)
        for h in (native_headers, gateway_headers)
    )
    has_install = any(
        'x-codex-installation-id' in container
        for container in (native_headers, gateway_headers, native_meta, gateway_meta)
    )
    has_turn_meta = any(
        'x-codex-turn-metadata' in container
        for container in (native_headers, gateway_headers, native_meta, gateway_meta)
    )

    required_gateway_formats = []
    for key in ('session-id', 'thread-id', 'x-codex-window-id'):
        if key in native_headers or key in gateway_headers:
            required_gateway_formats.append(key)
    if has_install or version_0177_plus:
        required_gateway_formats.append('x-codex-installation-id')

    required_native_formats = []
    if 'x-codex-installation-id' in native_headers or version_0177_plus:
        required_native_formats.append('x-codex-installation-id')

    required_gateway_checks = []
    if 'session-id' in gateway_headers and 'prompt_cache_key' in gateway_body:
        required_gateway_checks.append('session_matches_cache')
    if 'session_id' in gateway_meta and 'prompt_cache_key' in gateway_body:
        required_gateway_checks.append('metadata_session_matches')
    if 'thread_id' in gateway_meta and 'thread-id' in gateway_headers:
        required_gateway_checks.append('metadata_thread_matches')
    if 'x-codex-window-id' in gateway_meta and 'x-codex-window-id' in gateway_headers:
        required_gateway_checks.append('window_matches')
    if has_install or version_0177_plus:
        required_gateway_checks.append('metadata_installation_matches')
    if (has_install and has_turn_meta) or version_0177_plus:
        required_gateway_checks.extend((
            'turn_metadata_installation_matches',
            'header_turn_metadata_installation_matches',
            'body_turn_metadata_installation_matches',
        ))

    required_native_checks = []
    if 'x-codex-installation-id' in native_headers or version_0177_plus:
        required_native_checks.append('metadata_installation_matches')
    if ('x-codex-installation-id' in native_headers and (
            'x-codex-turn-metadata' in native_headers or 'x-codex-turn-metadata' in native_meta)) or version_0177_plus:
        required_native_checks.extend((
            'turn_metadata_installation_matches',
            'header_turn_metadata_installation_matches',
            'body_turn_metadata_installation_matches',
        ))

    for headers, meta, checks, prefix in (
        (native_headers, native_meta, required_native_checks, 'native'),
        (gateway_headers, gateway_meta, required_gateway_checks, 'gateway'),
    ):
        if (_parse_version_tuple(headers.get('version')) or ()) >= (0, 179, 0):
            checks.append('metadata_originator_matches')
            if 'originator' not in meta:
                missing_evidence.append('missing_' + prefix + '_metadata:originator')

    if not gateway_formats:
        missing_evidence.append('missing_identity_formats')
    else:
        for key in required_gateway_formats:
            value = gateway_formats.get(key)
            if not isinstance(value, str) or not value:
                missing_evidence.append('missing_identity_format:' + key)
        for key, value in gateway_formats.items():
            if key == 'x-codex-installation-id':
                if value != 'uuid':
                    identity.append('unexpected_identity_format:' + key)
                continue
            # The current observer reports UUID:<window> as other:38. Native
            # evidence must have the same shape; deeper window checks remain
            # explicitly unverified until a richer observer is installed.
            if value not in {'uuid', 'hex32'} and not (key == 'x-codex-window-id' and
                    value == native_formats.get(key) == 'other:38'):
                identity.append('unexpected_identity_format:' + key)

    for key in required_native_formats:
        value = native_formats.get(key)
        if not isinstance(value, str) or not value:
            missing_evidence.append('missing_native_identity_format:' + key)
    if 'x-codex-installation-id' in native_formats and native_formats['x-codex-installation-id'] != 'uuid':
        if 'unexpected_identity_format:x-codex-installation-id' not in identity:
            identity.append('unexpected_identity_format:x-codex-installation-id')

    for key in required_gateway_checks:
        if not isinstance(gateway_checks.get(key), bool):
            missing_evidence.append('missing_identity_check:' + key)
    for key in required_native_checks:
        if not isinstance(native_checks.get(key), bool):
            missing_evidence.append('missing_native_identity_check:' + key)
    if version_0177_plus:
        for header_name in ('x-codex-exclude-stream-fields', 'x-codex-exclude'):
            gw_val = gateway_headers.get(header_name)
            if not isinstance(gw_val, str) or not gw_val.strip():
                missing_evidence.append('missing_required_header:' + header_name)
            native_val = native_headers.get(header_name)
            if not isinstance(native_val, str) or not native_val.strip():
                missing_evidence.append('missing_native_required_header:' + header_name)

    headers = differences(native['headers'], gateway['headers'])
    comparable = []
    native_ua_contract = native.get('user_agent_contract')
    gateway_ua_contract = gateway.get('user_agent_contract')
    use_ua_contract = (isinstance(native_ua_contract, str) and bool(native_ua_contract)
                       and isinstance(gateway_ua_contract, str) and bool(gateway_ua_contract))
    for evidence in (native, gateway):
        values = copy.deepcopy(evidence['headers'])
        # Scoped identities and compressed byte counts are deliberately dynamic.
        # Presence/order, identity formats and relationships remain checked.
        for key in ('session-id', 'thread-id', 'x-codex-window-id', 'x-client-request-id',
                    'x-codex-installation-id', 'x-codex-turn-metadata', 'content-length'):
            if key in values:
                values[key] = '<dynamic>'
        if use_ua_contract and 'user-agent' in values:
            values['user-agent'] = evidence['user_agent_contract']
        comparable.append(values)
    header_contract = differences(*comparable)
    # Device/turn values are deliberately scoped by the existing contract.
    # Keep their raw difference paths visible without treating a value rewrite
    # alone as a body regression. The opaque embedded JSON is not asserted equal.
    dynamic = ('$.client_metadata.turn_id.', '$.client_metadata.root_turn_id.',
               '$.client_metadata.x-codex-installation-id.', '$.client_metadata.x-codex-turn-metadata.')
    scoped_differences = [p for p in body if p.startswith(dynamic)]
    body = [p for p in body if not p.startswith(dynamic)]
    body_records = [record for record in body_records if record['path'] in body]
    body_details = body_difference_details(native, gateway, body_records[:100])
    order_equal = native['header_order'] == gateway['header_order']
    status = ('drift' if body or identity or header_contract or not order_equal else
              'unverified' if missing_evidence else 'pass')
    # Differences remain visible even where they are not a body regression.
    result = {'status': status,
              'body_diff': body[:100], 'body_diff_details': body_details,
              'identity_failures': identity, 'header_diff': headers[:100],
              'scoped_identity_differences': scoped_differences,
              'identity_boundaries': ['opaque_turn_metadata_contents_unverified', 'window_uuid_suffix_relationship_unverified'],
              'header_contract_diff': header_contract[:100], 'header_order_equal': order_equal,
              'compression_equal': native['headers'].get('content-encoding') == gateway['headers'].get('content-encoding'),
              'wire_size_equal': native['wire_body_bytes'] == gateway['wire_body_bytes']}
    if missing_evidence:
        result['missing_evidence'] = missing_evidence
        if status == 'unverified':
            has_identity_gap = any('identity' in item for item in missing_evidence)
            result['reason'] = 'missing_identity_evidence' if has_identity_gap else 'missing_required_header_evidence'
    return result


def retain(root, now=None, max_bytes=512 << 20):
    """Delete only expired reports; refuse new probes if unexpired evidence fills disk."""
    import shutil
    now = time.time() if now is None else now
    root = Path(root)
    for run in root.glob('runs/*'):
        if not run.is_dir() or run.is_symlink():
            continue
        report = run / 'report.json'
        if not report.exists():
            continue  # Interrupted work requires diagnosis, not silent deletion.
        info = json.loads(report.read_text())
        days = 30 if info.get('status') == 'pass' else 90
        if now - info['finished_at'] > days * 86400:
            shutil.rmtree(run)
    # Binary caches and CLI state have separate limits. They are not evidence
    # and two official binaries alone can exceed the evidence allocation.
    total = sum(p.stat().st_size for name in ('runs', 'baselines', 'observer')
                for p in (root / name).rglob('*') if p.is_file() and not p.is_symlink())
    if total > max_bytes:
        raise ValueError('evidence_storage_full')
    return total
