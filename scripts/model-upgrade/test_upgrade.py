import importlib.util
import io
import json
from pathlib import Path
import tempfile
import unittest

HERE = Path(__file__).parent
SPEC = importlib.util.spec_from_file_location("model_upgrade", HERE / "upgrade.py")
assert SPEC and SPEC.loader
upgrade = importlib.util.module_from_spec(SPEC)
SPEC.loader.exec_module(upgrade)

OLD = HERE / "examples" / "catalog-old.json"
NEW = HERE / "examples" / "catalog-new.json"
INCOMPLETE = HERE / "examples" / "evidence-incomplete.json"
COMPLETE = HERE / "examples" / "evidence-complete.json"
FAILED = HERE / "examples" / "evidence-failed.json"
INVALID = HERE / "examples" / "invalid-catalog.json"


def invoke(*args):
    out, err = io.StringIO(), io.StringIO()
    old_stdout, old_stderr = upgrade.sys.stdout, upgrade.sys.stderr
    upgrade.sys.stdout, upgrade.sys.stderr = out, err
    try:
        code = upgrade.run_cli([str(arg) for arg in args])
    finally:
        upgrade.sys.stdout, upgrade.sys.stderr = old_stdout, old_stderr
    return code, out.getvalue(), err.getvalue()


def report(*extra):
    code, text, error = invoke("report", "--old", OLD, "--new", NEW, "--pinned-version", "0.177.3", "--format", "json", *extra)
    return code, json.loads(text) if text else None, error


def cell(document, stage_name, model, scenario, account):
    for stage in document["acceptance"]["stages"]:
        if stage["stage"] != stage_name:
            continue
        for item in stage["models"]:
            if item["model"] != model:
                continue
            for row in item["scenarios"]:
                if row["scenario"] == scenario:
                    return next(value for value in row["accounts"] if value["account"] == account)
    raise AssertionError(f"cell not found: {stage_name}/{model}/{scenario}/{account}")


class UpgradeToolTests(unittest.TestCase):
    def test_helper_script_stays_within_line_budget(self):
        self.assertLessEqual(len((HERE / "upgrade.py").read_text().splitlines()), 600)

    def test_compare_no_change_is_deterministic_and_successful(self):
        first = invoke("compare", "--old", OLD, "--new", OLD, "--pinned-version", "0.177.3", "--format", "json")
        second = invoke("compare", "--old", OLD, "--new", OLD, "--pinned-version", "0.177.3", "--format", "json")
        self.assertEqual(first[0], 0, first[2])
        self.assertEqual(first[1], second[1])
        human_first = invoke("compare", "--old", OLD, "--new", OLD, "--pinned-version", "0.177.3")
        human_second = invoke("compare", "--old", OLD, "--new", OLD, "--pinned-version", "0.177.3")
        self.assertEqual(human_first, human_second)
        document = json.loads(first[1])
        self.assertEqual(document["comparison"]["added"], [])
        self.assertEqual(document["comparison"]["removed"], [])
        self.assertEqual(document["comparison"]["changed"], [])
        self.assertEqual(document["interface_cases"], [])

    def test_compare_reports_add_remove_capabilities_aliases_and_cases(self):
        code, text, error = invoke("compare", "--old", OLD, "--new", NEW, "--pinned-version", "0.177.3", "--fixture-version", "0.177.3", "--format", "json")
        self.assertEqual(code, 0, error)
        document = json.loads(text)
        comparison = document["comparison"]
        self.assertEqual(comparison["added"], ["gpt-6.3-astra"])
        self.assertEqual(comparison["removed"], ["gpt-6.1-sol"])
        sol_fields = next(item for item in comparison["changed"] if item["model"] == "gpt-6.2-sol")["fields"]
        self.assertEqual({item["field"] for item in sol_fields}, {"context_window", "supported_reasoning_levels", "input_modalities"})
        self.assertEqual(len(comparison["aliases"]["added"]), 3)
        cases = {(item["model"], item["scenario"]) for item in document["interface_cases"]}
        self.assertIn(("gpt-6.3-astra", "responses_compact"), cases)
        self.assertIn(("gpt-6.2-sol", "input_image"), cases)
        wire = next(item for item in document["pre_release_checklist"] if item["id"] == "wire_layouts")
        self.assertIn("CodexExec0177NativeWireLayouts", wire["command"])
        self.assertIn("TestCodex0177HTTPWireReference", next(item for item in document["pre_release_checklist"] if item["id"] == "http_reference")["command"])

    def test_default_fixture_targets_current_linux_tests(self):
        code, output, error = invoke("compare", "--old", OLD, "--new", NEW, "--pinned-version", "0.179.0", "--format", "json")
        self.assertEqual(code, 0, error)
        commands = {item["id"]: item.get("command") for item in json.loads(output)["pre_release_checklist"]}
        self.assertIn("CodexExec0179NativeWireLayouts", commands["wire_layouts"])
        self.assertIn("TestCodex0179(HTTP|Isolation)", commands["http_reference"])
        self.assertIn("TestCodex0179TLSInterop", commands["tls_reference"])

    def test_invalid_catalog_has_clear_exit_64_without_traceback(self):
        code, output, error = invoke("compare", "--old", OLD, "--new", INVALID, "--format", "json")
        self.assertEqual(code, 64)
        self.assertEqual(output, "")
        document = json.loads(error)
        self.assertEqual((document["status"], document["exit_code"], document["error"]["code"]), ("error", 64, "input_error"))
        self.assertIn("slug 重复", error)
        self.assertNotIn("Traceback", error)

    def test_pinned_version_and_alias_inconsistency_fail_comparison(self):
        with tempfile.TemporaryDirectory() as tmp:
            catalog = Path(tmp) / "catalog.json"
            catalog.write_text(json.dumps({
                "catalog_version": "0.177.0",
                "aliases": {"new-alias": "missing-model"},
                "models": [{"slug": "gpt-test", "minimal_client_version": "0.177.4"}],
            }))
            code, text, error = invoke("compare", "--old", OLD, "--new", catalog, "--pinned-version", "0.177.3", "--format", "json")
            self.assertEqual(code, 1, error)
            issues = json.loads(text)["comparison"]["issues"]
            self.assertEqual({item["code"] for item in issues}, {"pinned_version_too_old", "alias_target_missing", "catalog_version_below_model_minimum"})

    def test_extra_passing_coverage_is_informational_and_cannot_fill_a_gap(self):
        evidence = json.loads(COMPLETE.read_text())
        evidence["expectations"].append({
            "stage": "provider_live",
            "model": "gpt-6.2-sol",
            "scenarios": ["responses_compact"],
        })
        evidence["observations"].extend([
            {"stage": "provider_live", "model": "gpt-6.2-sol", "scenario": "responses_compact", "account": "sample-a", "result": "pass"},
            {"stage": "provider_live", "model": "gpt-6.2-sol", "scenario": "responses_compact", "account": "sample-b", "result": "pass"},
        ])
        with tempfile.TemporaryDirectory() as tmp:
            extra = Path(tmp) / "extra.json"
            extra.write_text(json.dumps(evidence))
            code, document, error = report("--evidence", extra)
            self.assertEqual(code, 0, error)
            self.assertEqual(document["acceptance"]["status"], "pass")
            self.assertEqual(document["acceptance"]["summary"]["pass"], 26)
            self.assertEqual(len(document["acceptance"]["additional_expectations"]), 1)
            self.assertEqual(document["acceptance"]["findings"], [])

            evidence["observations"] = [
                row for row in evidence["observations"]
                if not (row["stage"] == "provider_live" and row["model"] == "gpt-6.3-astra"
                        and row["scenario"] == "responses_compact" and row["account"] == "sample-b")
            ]
            missing = Path(tmp) / "missing.json"
            missing.write_text(json.dumps(evidence))
            code, document, error = report("--evidence", missing)
            self.assertEqual(code, 2, error)
            self.assertEqual(document["acceptance"]["status"], "unverified")
            compact = cell(document, "provider_live", "gpt-6.3-astra", "responses_compact", "sample-b")
            self.assertEqual(compact["status"], "unverified")
            self.assertEqual(document["acceptance"]["additional_expectations"][0]["scenario"], "responses_compact")

    def test_human_report_total_status_matches_exit_and_json(self):
        code, text, error = invoke(
            "report", "--old", OLD, "--new", NEW, "--pinned-version", "0.176.9",
            "--evidence", COMPLETE,
        )
        self.assertEqual(code, 1, error)
        self.assertIn("总结论：失败", text)
        self.assertIn("证据矩阵结论：通过", text)
        self.assertNotIn("\n结论：通过\n", text)

    def test_every_expected_account_must_appear_in_an_expectation(self):
        evidence = json.loads(COMPLETE.read_text())
        for expectation in evidence["expectations"]:
            expectation["accounts"] = ["sample-a"]
        evidence["observations"] = [row for row in evidence["observations"] if row["account"] == "sample-a"]
        with tempfile.TemporaryDirectory() as tmp:
            path = Path(tmp) / "omitted-account.json"
            path.write_text(json.dumps(evidence))
            code, document, error = report("--evidence", path)
            self.assertEqual(code, 2, error)
            self.assertEqual(document["acceptance"]["status"], "unverified")
            self.assertEqual(document["acceptance"]["summary"]["missing_accounts"], 1)
            self.assertIn("missing_account_expectation", {item["code"] for item in document["acceptance"]["findings"]})

    def test_explicit_empty_pinned_version_and_evidence_fail_closed(self):
        code, output, error = invoke(
            "compare", "--old", OLD, "--new", NEW, "--pinned-version", "", "--format", "json",
        )
        self.assertEqual(code, 64)
        self.assertEqual(output, "")
        self.assertEqual(json.loads(error)["error"]["code"], "input_error")

        code, output, error = invoke(
            "report", "--old", OLD, "--new", NEW, "--pinned-version", "0.177.3",
            "--evidence", "", "--format", "json",
        )
        self.assertEqual(code, 64)
        self.assertEqual(output, "")
        self.assertEqual(json.loads(error)["error"]["code"], "input_error")

    def test_validation_errors_do_not_echo_sensitive_inputs(self):
        secrets = ["alice@secret-corp.com", "Bearer sk-live-SUPERSECRET999"]
        for secret in secrets:
            with self.subTest(secret=secret), tempfile.TemporaryDirectory() as tmp:
                evidence = json.loads(COMPLETE.read_text())
                evidence["expected_accounts"][0] = secret
                path = Path(tmp) / "sensitive.json"
                path.write_text(json.dumps(evidence))
                code, output, error = report("--evidence", path)
                self.assertEqual(code, 64)
                self.assertIsNone(output)
                self.assertNotIn(secret, error)
                self.assertNotIn("secret-corp", error)
                self.assertNotIn("SUPERSECRET", error)

        code, output, error = invoke(
            "compare", "--old", OLD, "--new", NEW, "--pinned-version", "Bearer secret", "--format", "json",
        )
        self.assertEqual(code, 64)
        self.assertEqual(output, "")
        self.assertNotIn("Bearer secret", error)

    def test_duplicate_success_same_account_does_not_fill_other_account_or_compact(self):
        code, document, error = report("--evidence", INCOMPLETE)
        self.assertEqual(code, 2, error)
        self.assertEqual(document["acceptance"]["status"], "unverified")
        self.assertEqual(document["acceptance"]["summary"]["observed_attempts"], 2)
        sample_a = cell(document, "offline_fixture", "gpt-6.3-astra", "responses_standard", "sample-a")
        sample_b = cell(document, "offline_fixture", "gpt-6.3-astra", "responses_standard", "sample-b")
        compact = cell(document, "offline_fixture", "gpt-6.3-astra", "responses_compact", "sample-a")
        self.assertEqual((sample_a["status"], sample_a["observations"]), ("pass", 2))
        self.assertEqual(sample_b["status"], "unverified")
        self.assertEqual(compact["status"], "unverified")
        self.assertIn("missing_observation", compact["reason_codes"])

    def test_comparison_issue_wins_over_passing_evidence_exit_code(self):
        code, document, error = report("--evidence", COMPLETE, "--pinned-version", "0.176.9")
        self.assertEqual(code, 1, error)
        self.assertTrue(document["comparison"]["issues"])
        self.assertEqual(document["acceptance"]["status"], "pass")
        self.assertEqual((document["status"], document["exit_code"]), ("fail", 1))

    def test_supplemented_evidence_passes_and_is_deterministic(self):
        first = report("--evidence", COMPLETE)
        second = report("--evidence", COMPLETE)
        self.assertEqual(first[0], 0, first[2])
        self.assertEqual(first[1], second[1])
        self.assertEqual(first[1]["acceptance"]["status"], "pass")
        self.assertEqual(first[1]["acceptance"]["summary"], {
            "expected_cells": 24, "fail": 0, "observed_attempts": 24, "pass": 24, "unverified": 0,
            "missing_accounts": 0, "additional_scenarios": 0,
        })

    def test_explicit_failure_exits_one_even_when_failure_is_compact(self):
        code, document, error = report("--evidence", FAILED)
        self.assertEqual(code, 1, error)
        self.assertEqual(document["acceptance"]["status"], "fail")
        failed = cell(document, "provider_live", "gpt-6.3-astra", "responses_compact", "sample-b")
        self.assertEqual(failed["status"], "fail")
        self.assertIn("compact_provider_error", failed["reason_codes"])

    def test_evidence_command_field_is_rejected_and_never_executed(self):
        with tempfile.TemporaryDirectory() as tmp:
            marker = Path(tmp) / "must-not-exist"
            evidence = Path(tmp) / "evidence.json"
            evidence.write_text(json.dumps({
                "schema": 1,
                "expected_accounts": ["sample-a", "sample-b"],
                "expectations": [{"stage": "offline_fixture", "model": "gpt-6.3-astra", "scenarios": ["responses_standard"]}],
                "observations": [],
                "command": f"touch {marker}",
            }))
            code, output, error = invoke("report", "--old", OLD, "--new", NEW, "--evidence", evidence, "--format", "json")
            self.assertEqual(code, 64)
            self.assertFalse(marker.exists())
            self.assertIn("未知顶层字段", json.loads(error)["error"]["message"])

    def test_missing_evidence_is_unverified_not_green(self):
        code, document, error = report()
        self.assertEqual(code, 2, error)
        self.assertEqual(document["acceptance"]["status"], "unverified")
        self.assertTrue(document["acceptance"]["coverage_gaps"])

    def test_catalog_directory_imports_codex_files(self):
        with tempfile.TemporaryDirectory() as tmp:
            root = Path(tmp)
            (root / "codex_a.json").write_text(json.dumps({"slug": "model-a", "minimal_client_version": "0.177.0"}))
            (root / "codex_b.json").write_text(json.dumps({"slug": "model-b", "minimal_client_version": "0.177.0"}))
            code, text, error = invoke("compare", "--old", root, "--new", root, "--pinned-version", "0.177.3", "--format", "json")
            self.assertEqual(code, 0, error)
            document = json.loads(text)
            self.assertEqual(document["comparison"]["added"], [])
            self.assertEqual(document["comparison"]["catalog_counts"]["new_models"], 2)


if __name__ == "__main__":
    unittest.main()
