#!/usr/bin/env python3
"""Offline tests for the model-upgrade preflight."""

from __future__ import annotations

import json
import os
import shutil
import subprocess
import sys
import tempfile
import textwrap
import unittest
from pathlib import Path


SCRIPT = Path(__file__).with_name("preflight.py").resolve()


class PreflightTest(unittest.TestCase):
    def setUp(self) -> None:
        self.temp = tempfile.TemporaryDirectory(prefix="s2a-preflight-test-")
        self.tool_temp = tempfile.TemporaryDirectory(prefix="s2a-preflight-tools-")
        self.root = Path(self.temp.name)
        self.tools_root = Path(self.tool_temp.name)
        self.write(
            "backend/go.mod", "module example.com/preflight\n\ngo 1.27.5\n"
        )
        self.write("backend/go.sum", "")
        self.write(
            "frontend/package.json",
            json.dumps({"name": "probe", "version": "1.0.0", "private": True}, indent=2) + "\n",
        )
        self.write(
            "frontend/pnpm-lock.yaml",
            "lockfileVersion: '9.0'\n\nsettings:\n  autoInstallPeers: true\n"
            "  excludeLinksFromLockfile: false\n\nimporters:\n  .: {}\n",
        )
        self.write("Dockerfile", "ARG GOLANG_IMAGE=golang:1.27.5-alpine\n")
        self.write("deploy/Dockerfile", "ARG GOLANG_IMAGE=golang:1.27.5-alpine\n")
        self.write("backend/Dockerfile", "FROM golang:1.27.5-alpine\n")
        self.write(
            ".github/workflows/backend-ci.yml",
            textwrap.dedent(
                """
                jobs:
                  test:
                    steps:
                      - uses: actions/setup-go@v6
                        with:
                          go-version-file: backend/go.mod
                          cache-dependency-path: backend/go.sum
                      - run: go version | grep -q 'go1.27.5'
                  lint:
                    steps:
                      - uses: actions/setup-go@v6
                        with:
                          go-version-file: backend/go.mod
                      - run: go version | grep -q 'go1.27.5'
                      - uses: golangci/golangci-lint-action@v9
                        with:
                          version: v2.14.0
                  frontend:
                    steps:
                      - uses: actions/setup-node@v6
                        with:
                          cache-dependency-path: frontend/pnpm-lock.yaml
                      - run: pnpm install --frozen-lockfile
                """
            ).lstrip(),
        )
        for name in ("release.yml", "security-scan.yml"):
            self.write(
                f".github/workflows/{name}",
                "steps:\n  - uses: actions/setup-go@v6\n    with:\n"
                "      go-version-file: backend/go.mod\n"
                "  - run: go version | grep -q 'go1.27.5'\n",
            )
        self.write(
            ".github/workflows/codex-alignment.yml",
            "steps:\n  - uses: actions/setup-go@v6\n    with:\n"
            "      go-version-file: backend/go.mod\n",
        )
        self.write("README.md", "baseline\n")
        self.git("init", "-q")
        self.git("config", "user.email", "preflight@example.invalid")
        self.git("config", "user.name", "Preflight Test")
        self.git("add", ".")
        self.git("commit", "-qm", "baseline")

    def tearDown(self) -> None:
        self.tool_temp.cleanup()
        self.temp.cleanup()

    def write(self, name: str, content: str) -> Path:
        path = self.root / name
        path.parent.mkdir(parents=True, exist_ok=True)
        path.write_text(content, encoding="utf-8")
        return path

    def git(self, *args: str) -> None:
        subprocess.run(["git", *args], cwd=self.root, check=True, stdout=subprocess.PIPE, stderr=subprocess.PIPE)
    def stage(self, *paths: str) -> None:
        self.git("add", "-A", "--", *paths)

    def fake(self, directory: Path, name: str, body: str) -> Path:
        path = directory / name
        path.write_text("#!/bin/sh\nset -eu\n" + body, encoding="utf-8")
        path.chmod(0o755)
        return path

    def fake_tools(self, *, gofmt_body: str = "exit 0\n", lint: str | None = "exit 0\n") -> dict[str, str]:
        directory = self.tools_root
        directory.mkdir(exist_ok=True)
        git = shutil.which("git")
        self.assertIsNotNone(git)
        os.symlink(git, directory / "git")
        self.fake(directory, "go", "if [ \"$1\" = version ]; then echo 'go version go1.27.5 fake/arm64'; else exit 0; fi\n")
        self.fake(directory, "gofmt", gofmt_body)
        if lint is not None:
            self.fake(
                directory,
                "golangci-lint",
                "if [ \"$1\" = --version ]; then echo 'golangci-lint has version 2.14.0'; exit 0; fi\n" + lint,
            )
        env = os.environ.copy()
        env.update({"PATH": str(directory), "PYTHONDONTWRITEBYTECODE": "1", "GIT_OPTIONAL_LOCKS": "0"})
        return env

    def run_preflight(self, *args: str, env: dict[str, str] | None = None) -> subprocess.CompletedProcess[str]:
        run_env = env or os.environ.copy()
        run_env.setdefault("PYTHONDONTWRITEBYTECODE", "1")
        return subprocess.run(
            [sys.executable, str(SCRIPT), "--baseline", "HEAD", *args],
            cwd=self.root,
            env=run_env,
            text=True,
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            timeout=20,
        )

    def json_result(self, process: subprocess.CompletedProcess[str]) -> dict[str, object]:
        try:
            return json.loads(process.stdout)
        except json.JSONDecodeError as exc:
            self.fail(f"invalid JSON output: {exc}\nstdout={process.stdout}\nstderr={process.stderr}")

    def snapshot(self) -> dict[str, tuple[bytes, int]]:
        result = {}
        for path in self.root.rglob("*"):
            if path.is_file() and ".git" not in path.parts:
                result[path.relative_to(self.root).as_posix()] = (path.read_bytes(), path.stat().st_mode)
        return result

    def assert_read_only(self, before: dict[str, tuple[bytes, int]]) -> None:
        self.assertEqual(before, self.snapshot())

    @staticmethod
    def check(data: dict[str, object], check_id: str) -> dict[str, object]:
        return next(item for item in data["checks"] if item["check_id"] == check_id)

    def test_text_and_json_pass_are_read_only(self) -> None:
        self.write("scripts/model-upgrade/sample.py", "VALUE = 1\n")
        self.stage("scripts/model-upgrade/sample.py")
        before = self.snapshot()
        index_before = (self.root / ".git/index").read_bytes()
        text = self.run_preflight()
        self.assertEqual(text.returncode, 0, text.stderr or text.stdout)
        self.assertIn("Sub2API model-upgrade preflight: PASS", text.stdout)
        self.assertIn("changed_files: changed-file formatting is clean", text.stdout)
        machine = self.run_preflight("--json")
        self.assertEqual(machine.returncode, 0, machine.stderr or machine.stdout)
        data = self.json_result(machine)
        self.assertEqual(data["status"], "pass")
        self.assertEqual(data["exit_code"], 0)
        self.assertEqual(data["repository"]["changed_file_count"], 1)
        self.assertNotEqual(data["repository"]["branch"], "detached")
        self.assertEqual(self.check(data, "toolchain_alignment")["status"], "pass")
        self.assertEqual(self.check(data, "read_only")["status"], "pass")
        self.assertNotIn(str(self.root), machine.stdout)
        self.assert_read_only(before)
        self.assertEqual((self.root / ".git/index").read_bytes(), index_before)

    def test_toolchain_version_mismatch_fails(self) -> None:
        path = self.root / ".github/workflows/security-scan.yml"
        path.write_text(path.read_text().replace("go1.27.5", "go1.27.4"), encoding="utf-8")
        self.stage(".github/workflows/security-scan.yml")
        before = self.snapshot()
        process = self.run_preflight("--json")
        self.assertEqual(process.returncode, 1, process.stderr or process.stdout)
        data = self.json_result(process)
        self.assertEqual(data["status"], "fail")
        check = self.check(data, "toolchain_alignment")
        self.assertEqual(check["status"], "fail")
        self.assertTrue(any("go1.27.4" in detail for detail in check["details"]))
        self.assert_read_only(before)

    def test_unpinned_go_build_image_fails(self) -> None:
        path = self.root / "backend/Dockerfile"
        path.write_text(path.read_text().replace("golang:1.27.5-alpine", "golang"), encoding="utf-8")
        self.stage("backend/Dockerfile")
        process = self.run_preflight("--json")
        self.assertEqual(process.returncode, 1, process.stderr or process.stdout)
        data = self.json_result(process)
        check = self.check(data, "toolchain_alignment")
        self.assertEqual(check["status"], "fail")
        self.assertTrue(any("not version-pinned" in detail for detail in check["details"]))

    def test_format_mismatch_fails_with_exit_1(self) -> None:
        self.write("backend/pkg/bad.go", "package pkg\nfunc Bad( ){ }\n")
        self.stage("backend/pkg/bad.go")
        env = self.fake_tools(gofmt_body="echo backend/pkg/bad.go\nexit 0\n")
        before = self.snapshot()
        process = self.run_preflight("--json", env=env)
        self.assertEqual(process.returncode, 1, process.stderr or process.stdout)
        data = self.json_result(process)
        check = self.check(data, "changed_files")
        self.assertEqual(check["status"], "fail")
        self.assertTrue(any("gofmt required" in detail for detail in check["details"]))
        self.assert_read_only(before)

    def test_unused_code_hint_fails_with_exit_1(self) -> None:
        self.write("backend/pkg/unused.go", "package pkg\n")
        self.stage("backend/pkg/unused.go")
        env = self.fake_tools(lint="echo 'backend/pkg/unused.go:3:6: func unused is unused (unused)' >&2\nexit 1\n")
        process = self.run_preflight("--json", env=env)
        self.assertEqual(process.returncode, 1, process.stderr or process.stdout)
        data = self.json_result(process)
        check = self.check(data, "go_lint_hints")
        self.assertEqual(check["status"], "fail")
        self.assertTrue(any("unused" in detail for detail in check["details"]))

    def test_missing_linter_is_required_incomplete_with_exit_2(self) -> None:
        self.write("backend/pkg/unused.go", "package pkg\n")
        self.stage("backend/pkg/unused.go")
        env = self.fake_tools(lint=None)
        process = self.run_preflight("--json", env=env)
        self.assertEqual(process.returncode, 2, process.stderr or process.stdout)
        data = self.json_result(process)
        check = self.check(data, "go_lint_hints")
        self.assertEqual(check["status"], "incomplete")
        self.assertTrue(check["required"])
        self.assertIn("golangci-lint", check["follow_up"])

    def test_linter_timeout_is_required_incomplete_with_exit_2(self) -> None:
        self.write("backend/pkg/unused.go", "package pkg\n")
        self.stage("backend/pkg/unused.go")
        env = self.fake_tools(lint="/bin/sleep 5\n")
        process = self.run_preflight("--json", "--time-budget", "2", "--lint-timeout", "1", env=env)
        self.assertEqual(process.returncode, 2, process.stderr or process.stdout)
        data = self.json_result(process)
        check = self.check(data, "go_lint_hints")
        self.assertEqual(check["status"], "incomplete")
        self.assertIn("budget", check["summary"])
        self.assertTrue(check["follow_up"])

    def test_go_version_timeout_or_failure_after_banner_is_incomplete(self) -> None:
        self.write("backend/pkg/good.go", "package pkg\n")
        self.stage("backend/pkg/good.go")
        env = self.fake_tools()
        cases = (
            ("echo 'go version go1.27.5 fake/arm64'\n/bin/sleep 4\n", "timed out"),
            ("echo 'go version go1.27.5 fake/arm64'\nexit 7\n", "exited 7"),
        )
        for body, reason in cases:
            with self.subTest(reason=reason):
                self.fake(self.tools_root, "go", body)
                process = self.run_preflight("--json", env=env)
                self.assertEqual(process.returncode, 2, process.stderr or process.stdout)
                data = self.json_result(process)
                check = self.check(data, "local_go")
                self.assertEqual(check["status"], "incomplete")
                self.assertIn("not verified", check["summary"])
                self.assertIn(reason, (check["reason"] or "").lower())

    def test_linter_version_timeout_or_failure_after_banner_is_incomplete(self) -> None:
        self.write("backend/pkg/good.go", "package pkg\n")
        self.stage("backend/pkg/good.go")
        env = self.fake_tools()
        cases = (
            ("echo 'golangci-lint has version 2.14.0'\n/bin/sleep 4\n", "timed out"),
            ("echo 'golangci-lint has version 2.14.0'\nexit 7\n", "exited 7"),
        )
        for body, reason in cases:
            with self.subTest(reason=reason):
                self.fake(self.tools_root, "golangci-lint", body)
                process = self.run_preflight("--json", env=env)
                self.assertEqual(process.returncode, 2, process.stderr or process.stdout)
                data = self.json_result(process)
                check = self.check(data, "go_lint_hints")
                self.assertEqual(check["status"], "incomplete")
                self.assertIn("did not complete", check["summary"])
                self.assertIn(reason, (check["reason"] or "").lower())

    def test_go_lock_drift_fails_with_exit_1(self) -> None:
        self.write("backend/go.sum", "example.com/dependency v1.0.0 h1:new\n")
        self.stage("backend/go.sum")
        directory = self.tools_root
        directory.mkdir(exist_ok=True)
        os.symlink(shutil.which("git"), directory / "git")
        self.fake(
            directory,
            "go",
            "if [ \"$1\" = version ]; then echo 'go version go1.27.5 fake/arm64'; exit 0; fi\n"
            "echo 'diff --git a/backend/go.mod b/backend/go.mod'\nexit 1\n",
        )
        env = os.environ.copy()
        env.update({"PATH": str(directory), "PYTHONDONTWRITEBYTECODE": "1", "GIT_OPTIONAL_LOCKS": "0"})
        process = self.run_preflight("--json", env=env)
        self.assertEqual(process.returncode, 1, process.stderr or process.stdout)
        data = self.json_result(process)
        self.assertEqual(self.check(data, "dependency_locks")["status"], "fail")

    @unittest.skipUnless(shutil.which("pnpm"), "pnpm is not available")
    def test_frontend_lock_drift_fails_offline_with_exit_1_and_no_writes(self) -> None:
        package = self.root / "frontend/package.json"
        payload = json.loads(package.read_text())
        payload["dependencies"] = {"is-number": "7.0.0"}
        package.write_text(json.dumps(payload, indent=2) + "\n", encoding="utf-8")
        self.stage("frontend/package.json")
        before = self.snapshot()
        process = self.run_preflight("--json", "--time-budget", "10", "--dependency-timeout", "5")
        self.assertEqual(process.returncode, 1, process.stderr or process.stdout)
        data = self.json_result(process)
        self.assertEqual(self.check(data, "dependency_locks")["status"], "fail")
        self.assert_read_only(before)

    def test_staged_bad_syntax_beats_fixed_worktree(self) -> None:
        self.write("sample.py", "VALUE =\n")
        self.stage("sample.py")
        self.write("sample.py", "VALUE = 1\n")
        process = self.run_preflight("--json")
        self.assertEqual(process.returncode, 1, process.stderr or process.stdout)
        data = self.json_result(process)
        self.assertEqual(self.check(data, "changed_files")["status"], "fail")
        snapshot_check = self.check(data, "staged_snapshot")
        self.assertEqual(snapshot_check["status"], "incomplete")
        self.assertTrue(any("not staged: sample.py" in detail for detail in snapshot_check["details"]))

    def test_unstaged_only_change_is_incomplete(self) -> None:
        self.write("sample.py", "VALUE = 1\n")
        process = self.run_preflight("--json")
        self.assertEqual(process.returncode, 2, process.stderr or process.stdout)
        data = self.json_result(process)
        self.assertEqual(self.check(data, "staged_snapshot")["status"], "incomplete")

    def test_deleted_only_caller_lints_affected_package_without_diff_filter(self) -> None:
        self.write("backend/pkg/a.go", "package pkg\nfunc used() {}\n")
        self.write("backend/pkg/b.go", "package pkg\nfunc Use() { used() }\n")
        self.stage("backend/pkg")
        self.git("commit", "-qm", "add caller package")
        (self.root / "backend/pkg/b.go").unlink()
        self.stage("backend/pkg/b.go")
        env = self.fake_tools(lint=(
            "case \" $* \" in *--new-from-rev*) echo diff-filter-used >&2; exit 2;; esac\n"
            "case \" $* \" in *./pkg*) echo 'backend/pkg/a.go:2:6: func used is unused (unused)' >&2; exit 1;; esac\n"
            "echo package-not-selected >&2\nexit 2\n"
        ))
        process = self.run_preflight("--json", env=env)
        self.assertEqual(process.returncode, 1, process.stderr or process.stdout)
        data = self.json_result(process)
        check = self.check(data, "go_lint_hints")
        self.assertEqual(check["status"], "fail")
        self.assertTrue(any("unused" in detail for detail in check["details"]))

    def test_commented_ci_gates_fail(self) -> None:
        path = self.root / ".github/workflows/backend-ci.yml"
        text = path.read_text().replace("cache-dependency-path:", "# cache-dependency-path:")
        text = text.replace("- run: go version | grep", "# - run: go version | grep")
        text = text.replace("- run: pnpm install --frozen-lockfile", "# - run: pnpm install --frozen-lockfile")
        path.write_text(text, encoding="utf-8")
        self.stage(".github/workflows/backend-ci.yml")
        process = self.run_preflight("--json")
        self.assertEqual(process.returncode, 1, process.stderr or process.stdout)
        data = self.json_result(process)
        self.assertEqual(self.check(data, "toolchain_alignment")["status"], "fail")
        self.assertEqual(self.check(data, "lockfile_contract")["status"], "fail")

    def test_inline_disabled_frozen_lockfile_fails(self) -> None:
        path = self.root / ".github/workflows/backend-ci.yml"
        path.write_text(path.read_text().replace("--frozen-lockfile", "--frozen-lockfile=false"), encoding="utf-8")
        self.stage(".github/workflows/backend-ci.yml")
        process = self.run_preflight("--json")
        self.assertEqual(process.returncode, 1, process.stderr or process.stdout)
        data = self.json_result(process)
        check = self.check(data, "lockfile_contract")
        self.assertEqual(check["status"], "fail")
        self.assertTrue(any("frozen pnpm install" in detail for detail in check["details"]))

    def test_disabled_frozen_lockfile_step_fails(self) -> None:
        path = self.root / ".github/workflows/backend-ci.yml"
        step = "      - run: pnpm install --frozen-lockfile\n"
        disabled = "      - if: ${{ false }}\n        run: pnpm install --frozen-lockfile\n"
        path.write_text(path.read_text().replace(step, disabled), encoding="utf-8")
        self.stage(".github/workflows/backend-ci.yml")
        process = self.run_preflight("--json")
        self.assertEqual(process.returncode, 1, process.stderr or process.stdout)
        data = self.json_result(process)
        check = self.check(data, "lockfile_contract")
        self.assertEqual(check["status"], "fail")
        self.assertTrue(any("frozen pnpm install" in detail for detail in check["details"]))

    def test_invalid_utf8_json_fails_instead_of_skipping(self) -> None:
        (self.root / "sample.json").write_bytes(b'{"x":"\xff"}\n')
        self.stage("sample.json")
        process = self.run_preflight("--json")
        self.assertEqual(process.returncode, 1, process.stderr or process.stdout)
        data = self.json_result(process)
        check = self.check(data, "changed_files")
        self.assertEqual(check["status"], "fail")
        self.assertTrue(any("invalid UTF-8" in detail for detail in check["details"]))

    @unittest.skipUnless(shutil.which("pnpm"), "pnpm is not available")
    def test_pnpm_project_config_error_is_incomplete_not_drift(self) -> None:
        package = self.root / "frontend/package.json"
        payload = json.loads(package.read_text())
        payload["packageManager"] = "npm@10.9.0"
        package.write_text(json.dumps(payload, indent=2) + "\n", encoding="utf-8")
        self.stage("frontend/package.json")
        process = self.run_preflight("--json", "--time-budget", "10", "--dependency-timeout", "5")
        self.assertEqual(process.returncode, 2, process.stderr or process.stdout)
        data = self.json_result(process)
        check = self.check(data, "dependency_locks")
        self.assertEqual(check["status"], "incomplete")
        self.assertTrue(any("configured to use npm" in detail for detail in check["details"]))

    @unittest.skipUnless(shutil.which("pnpm"), "pnpm is not available")
    def test_pnpm_lockfile_config_mismatch_is_failure_with_output(self) -> None:
        package = self.root / "frontend/package.json"
        payload = json.loads(package.read_text())
        payload["description"] = "force manifest change"
        package.write_text(json.dumps(payload, indent=2) + "\n", encoding="utf-8")
        self.write("frontend/.npmrc", "auto-install-peers=false\n")
        self.stage("frontend/package.json", "frontend/.npmrc")
        process = self.run_preflight("--json", "--time-budget", "10", "--dependency-timeout", "5")
        self.assertEqual(process.returncode, 1, process.stderr or process.stdout)
        data = self.json_result(process)
        check = self.check(data, "dependency_locks")
        self.assertEqual(check["status"], "fail")
        self.assertTrue(any("ERR_PNPM_LOCKFILE_CONFIG_MISMATCH" in detail for detail in check["details"]))

    def test_go_offline_environment_and_lint_are_isolated(self) -> None:
        self.write("backend/pkg/safe.go", "package pkg\n")
        self.stage("backend/pkg/safe.go")
        env = self.fake_tools(lint="printf 'snapshot-only\\n' >> go.sum\nexit 0\n")
        self.fake(
            self.tools_root,
            "go",
            "if [ \"$1\" = version ]; then\n"
            "  [ \"${GOPRIVATE-}\" = '' ] && [ \"${GONOPROXY-}\" = '' ] && [ \"${GONOSUMDB-}\" = '' ] && [ \"${GOINSECURE-}\" = '' ] && [ \"${GOWORK-}\" = 'off' ] && [ \"${GOPROXY-}\" = 'off' ] || { echo unsafe-go-env >&2; exit 9; }\n"
            "  echo 'go version go1.27.5 fake/arm64'; exit 0\n"
            "fi\nexit 0\n",
        )
        env.update({"GOPRIVATE": "corp.example", "GONOPROXY": "corp.example", "GONOSUMDB": "corp.example",
                    "GOINSECURE": "corp.example", "GOWORK": "/tmp/outside/work"})
        before = (self.root / "backend/go.sum").read_bytes()
        index_before = (self.root / ".git/index").read_bytes()
        process = self.run_preflight("--json", env=env)
        self.assertEqual(process.returncode, 0, process.stderr or process.stdout)
        data = self.json_result(process)
        self.assertEqual(self.check(data, "local_go")["status"], "pass")
        self.assertEqual(self.check(data, "go_lint_hints")["status"], "pass")
        self.assertEqual(self.check(data, "read_only")["status"], "pass")
        self.assertEqual((self.root / "backend/go.sum").read_bytes(), before)
        self.assertEqual((self.root / ".git/index").read_bytes(), index_before)

    def test_corepack_network_is_disabled_and_cache_miss_is_incomplete(self) -> None:
        package = self.root / "frontend/package.json"
        payload = json.loads(package.read_text())
        payload["description"] = "force Corepack check"
        package.write_text(json.dumps(payload, indent=2) + "\n", encoding="utf-8")
        self.stage("frontend/package.json")
        env = self.fake_tools()
        self.fake(
            self.tools_root,
            "pnpm",
            "if [ \"${COREPACK_ENABLE_NETWORK-}\" != 0 ]; then\n"
            "  echo 'Corepack network was not disabled' >&2\n"
            "  exit 9\n"
            "fi\n"
            "echo 'Corepack cannot download the uncached pnpm version' >&2\n"
            "exit 1\n",
        )
        process = self.run_preflight("--json", "--time-budget", "10", "--dependency-timeout", "5", env=env)
        self.assertEqual(process.returncode, 2, process.stderr or process.stdout)
        data = self.json_result(process)
        check = self.check(data, "dependency_locks")
        self.assertEqual(check["status"], "incomplete")
        self.assertTrue(any("cannot download" in detail for detail in check["details"]))

    def test_git_clean_filter_is_neutralized_before_worktree_checks(self) -> None:
        self.write(".gitattributes", "*.py filter=local\n")
        self.write("sample.py", "VALUE = 0\n")
        self.stage(".gitattributes", "sample.py")
        self.git("commit", "-qm", "clean filter baseline")
        self.write("sample.py", "VALUE = 1\n")
        self.stage("sample.py")
        self.write("sample.py", "VALUE = 2\n")
        marker = self.root / ".git/preflight-filter-ran"
        self.git("config", "filter.local.clean", f"/usr/bin/touch {marker} && /bin/cat")
        process = self.run_preflight("--json")
        self.assertEqual(process.returncode, 2, process.stderr or process.stdout)
        data = self.json_result(process)
        self.assertFalse(marker.exists(), "preflight ran the repository clean filter")
        self.assertEqual(self.check(data, "staged_snapshot")["status"], "incomplete")
        self.assertEqual(self.check(data, "read_only")["status"], "pass")

    def test_git_process_filter_is_neutralized_before_worktree_checks(self) -> None:
        self.write(".gitattributes", "*.py filter=local\n")
        self.write("sample.py", "VALUE = 0\n")
        self.stage(".gitattributes", "sample.py")
        self.git("commit", "-qm", "process filter baseline")
        self.write("sample.py", "VALUE = 1\n")
        self.stage("sample.py")
        self.write("sample.py", "VALUE = 2\n")
        marker = self.root / ".git/preflight-process-ran"
        self.git("config", "filter.local.process", f"/usr/bin/touch {marker} && exit 1")
        process = self.run_preflight("--json")
        self.assertEqual(process.returncode, 2, process.stderr or process.stdout)
        data = self.json_result(process)
        self.assertFalse(marker.exists(), "preflight ran the repository process filter")
        self.assertEqual(self.check(data, "staged_snapshot")["status"], "incomplete")
        self.assertEqual(self.check(data, "read_only")["status"], "pass")

    @unittest.skipUnless(shutil.which("pnpm"), "pnpm is not available")
    def test_pnpm_does_not_auto_switch_package_manager_version(self) -> None:
        package = self.root / "frontend/package.json"
        payload = json.loads(package.read_text())
        payload["packageManager"] = "pnpm@9.0.0"
        package.write_text(json.dumps(payload, indent=2) + "\n", encoding="utf-8")
        self.write("frontend/.npmrc", "manage-package-manager-versions=true\n")
        self.stage("frontend/package.json", "frontend/.npmrc")
        inherited_home = self.root / ".inherited-pnpm-home"
        env = os.environ.copy()
        env["PNPM_HOME"] = str(inherited_home)
        process = self.run_preflight("--json", "--time-budget", "10", "--dependency-timeout", "5", env=env)
        self.assertEqual(process.returncode, 0, process.stderr or process.stdout)
        data = self.json_result(process)
        self.assertEqual(self.check(data, "dependency_locks")["status"], "pass")
        self.assertFalse(inherited_home.exists(), "pnpm used inherited PNPM_HOME instead of the isolated temp home")

    def test_standard_lfs_config_and_restricted_path_without_cat_neutralize_filters(self) -> None:
        self.write(".gitattributes", "*.go filter=lfs\n")
        self.write("backend/pkg/lfs_checked.go", "package pkg\nfunc Base() {}\n")
        no_lfs = ("-c", "filter.lfs.clean=", "-c", "filter.lfs.smudge=", "-c", "filter.lfs.process=", "-c", "filter.lfs.required=false")
        self.git(*no_lfs, "add", "-A", "--", ".gitattributes", "backend/pkg/lfs_checked.go")
        self.git(*no_lfs, "commit", "-qm", "lfs baseline")
        staged_bytes = b"package pkg\nfunc Staged() {}\n"
        (self.root / "backend/pkg/lfs_checked.go").write_bytes(staged_bytes)
        self.git(*no_lfs, "add", "--", "backend/pkg/lfs_checked.go")
        index_before = (self.root / ".git/index").read_bytes()
        self.write("backend/pkg/lfs_checked.go", "package pkg\nfunc Worktree() {}\n")
        before = self.snapshot()
        snap_copy = self.tools_root / "snapshot-lfs-checked.go"
        marker = self.tools_root / "git-lfs-ran"
        lfs_config = self.tools_root / "lfs.gitconfig"
        lfs_config.write_text(
            '[filter "lfs"]\n\tclean = git-lfs clean -- %f\n\tsmudge = git-lfs smudge -- %f\n'
            "\tprocess = git-lfs filter-process\n\trequired = true\n",
            encoding="utf-8",
        )
        env = self.fake_tools(
            gofmt_body='"$TEST_PYTHON" -c "import os, shutil; shutil.copyfile(\'backend/pkg/lfs_checked.go\', os.environ[\'SNAP_COPY\'])"\nexit 0\n'
        )
        self.fake(self.tools_root, "git-lfs", ': > "$LFS_MARKER"\nexit 1\n')
        env.update({"GIT_CONFIG_GLOBAL": str(lfs_config), "GIT_CONFIG_NOSYSTEM": "1",
                    "TEST_PYTHON": sys.executable, "SNAP_COPY": str(snap_copy), "LFS_MARKER": str(marker)})
        self.assertIsNone(shutil.which("cat", path=env["PATH"]))
        process = self.run_preflight("--json", env=env)
        self.assertEqual(process.returncode, 2, process.stderr or process.stdout)
        data = self.json_result(process)
        self.assertFalse(marker.exists(), "preflight executed global LFS filter")
        self.assertEqual(self.check(data, "changed_files")["status"], "pass")
        self.assertEqual(self.check(data, "staged_snapshot")["status"], "incomplete")
        self.assertEqual(self.check(data, "go_lint_hints")["status"], "pass")
        self.assertEqual(self.check(data, "read_only")["status"], "pass")
        index_blob = subprocess.check_output(["git", *no_lfs, "cat-file", "-p", ":backend/pkg/lfs_checked.go"], cwd=self.root)
        self.assertEqual(index_blob, staged_bytes)
        self.assertEqual(snap_copy.read_bytes(), index_blob)
        self.assertEqual((self.root / ".git/index").read_bytes(), index_before)
        self.assert_read_only(before)


if __name__ == "__main__":
    unittest.main(verbosity=2)
