#!/usr/bin/env python3
"""Offline, incremental preflight for Sub2API model-upgrade work.
This script only reads the repository. It never formats, installs, fetches,
builds, tests, or updates dependency files. External commands run with network
access disabled where the tool supports an offline switch.
"""
from __future__ import annotations
import argparse
import ast
import hashlib
import json
import os
import re
import shutil
import signal
import subprocess
import sys
import tempfile
import time
from dataclasses import asdict, dataclass, field
from pathlib import Path
from typing import Sequence
DEFAULT_TIME_BUDGET = 30.0
DEFAULT_LINT_TIMEOUT = 20.0
DEFAULT_DEPENDENCY_TIMEOUT = 10.0
REQUIRED_ASSERTION_WORKFLOWS = {
    ".github/workflows/backend-ci.yml",
    ".github/workflows/release.yml",
    ".github/workflows/security-scan.yml",
}
GO_ENV_CLEAR = ("GOPRIVATE", "GONOPROXY", "GONOSUMDB", "GOINSECURE", "GOVCS", "GOENV", "GOWORK", "GOFLAGS")
TEXT_SUFFIXES = {".py", ".json", ".go", ".yml", ".yaml", ".md", ".sh", ".js", ".jsx", ".ts", ".tsx", ".vue", ".cjs", ".mjs"}
PNPM_LOCK_ERRORS = ("ERR_PNPM_OUTDATED_LOCKFILE", "ERR_PNPM_LOCKFILE_CONFIG_MISMATCH", "specifiers in the lockfile")
REMOTE_CI = [
    "backend-ci.yml: unit/integration tests, frontend install/typecheck/vitest, full golangci-lint, shell checks",
    "security-scan.yml: govulncheck, pnpm audit exception/audit checks",
    "codex-alignment.yml: Python contracts, codexprobe race test, targeted Go regressions",
    "release.yml: cross-platform binaries, image matrix/build/publish, release smoke checks",
]
class PreflightError(RuntimeError):
    """A local invocation or repository error."""
def strip_comment(line: str) -> str:
    single = double = escaped = False
    for index, char in enumerate(line):
        if escaped:
            escaped = False
            continue
        if char == "\\" and double:
            escaped = True
        elif char == "'" and not double:
            single = not single
        elif char == '"' and not single:
            double = not double
        elif char == "#" and not single and not double and (index == 0 or line[index - 1].isspace()):
            return line[:index]
    return line
@dataclass
class CommandResult:
    exit_code: int | None
    stdout: str
    stderr: str
    timed_out: bool = False
    error: str | None = None
    @property
    def output(self) -> str:
        return "\n".join(part.strip() for part in (self.stdout, self.stderr) if part.strip())
@dataclass
class Check:
    check_id: str
    status: str
    required: bool
    duration_ms: int
    summary: str
    details: list[str] = field(default_factory=list)
    reason: str | None = None
    follow_up: str | None = None
class Preflight:
    def __init__(self, root: Path, baseline: str, budget: float, lint_timeout: float, dependency_timeout: float):
        self.root = root
        self.snapshot: Path | None = None
        self.baseline_input = baseline
        self.budget = budget
        self.lint_timeout = lint_timeout
        self.dependency_timeout = dependency_timeout
        self.started = time.monotonic()
        self.deadline = self.started + budget
        self.checks: list[Check] = []
        self.changed: list[str] = []
        self.index_status: dict[str, str] = {}
        self.unstaged: list[str] = []
        self.untracked: list[str] = []
        self.tracked: list[str] = []
        self.head = ""
        self.branch = ""
        self.baseline_sha = ""
        self.go_version = ""
        self._state_before = ""
        self._go_checked = False
        self._go_found: str | None = None
        self._go_check: Check | None = None
        self._filter_config_args: tuple[str, ...] = ()
    def remaining(self) -> float:
        return max(0.0, self.deadline - time.monotonic())
    def sanitize(self, text: str) -> str:
        text = text.replace(str(self.root), "<repo>")
        if self.snapshot:
            text = text.replace(str(self.snapshot), "<snapshot>")
        home = str(Path.home())
        if home and home != "/":
            text = text.replace(home, "<home>")
        return text
    def discover_filter_overrides(self) -> None:
        result = self.run(["git", "config", "--get-regexp", r"^filter\..*\.(clean|smudge|process)$"],
                          cwd=self.root, timeout=3.0)
        if result.timed_out or result.error or result.exit_code not in (0, 1):
            raise PreflightError("cannot inspect Git filter configuration: " + (result.error or result.output))
        names = set()
        for line in result.stdout.splitlines():
            if match := re.match(r"filter\.(.+)\.(?:clean|smudge|process)(?:\s|$)", line):
                names.add(match.group(1))
        args: list[str] = []
        for name in sorted(names):
            args.extend(["-c", f"filter.{name}.clean=", "-c", f"filter.{name}.smudge=",
                         "-c", f"filter.{name}.process=", "-c", f"filter.{name}.required=false"])
        self._filter_config_args = tuple(args)
    def git_args(self, *args: str) -> list[str]:
        return ["git", *self._filter_config_args, *args]
    def run(self, argv: Sequence[str], *, cwd: Path | None = None, timeout: float | None = None,
            offline: bool = True, extra_env: dict[str, str] | None = None,
            respect_budget: bool = True) -> CommandResult:
        start = time.monotonic()
        allowance = timeout if timeout is not None else (self.remaining() if respect_budget else 5.0)
        if respect_budget:
            allowance = min(allowance, self.remaining())
        if allowance <= 0.05:
            return CommandResult(None, "", "", timed_out=True,
                                 error="global time budget exhausted before command start")
        env = os.environ.copy()
        for key in GO_ENV_CLEAR:
            env.pop(key, None)
        if offline:
            env.update({
                "CI": "1",
                "NO_COLOR": "1",
                "GIT_TERMINAL_PROMPT": "0",
                "GOTOOLCHAIN": "local",
                "GOPROXY": "off",
                "GOSUMDB": "off",
                "GONOSUMDB": "",
                "GOPRIVATE": "",
                "GONOPROXY": "",
                "GOINSECURE": "",
                "GOVCS": "public",
                "GOENV": "off",
                "GOWORK": "off",
                "GOMAXPROCS": "1",
                "GIT_OPTIONAL_LOCKS": "0",
                "npm_config_offline": "true",
                "npm_config_manage_package_manager_versions": "false",
                "COREPACK_ENABLE_PROJECT_SPEC": "0",
                "COREPACK_ENABLE_NETWORK": "0",
                "COREPACK_ENABLE_DOWNLOAD_PROMPT": "0",
            })
        if extra_env:
            env.update(extra_env)
        try:
            proc = subprocess.Popen(
                list(argv), cwd=cwd or self.snapshot or self.root, env=env, text=True, encoding="utf-8",
                errors="replace", stdout=subprocess.PIPE, stderr=subprocess.PIPE,
                start_new_session=(os.name != "nt"),
            )
        except OSError as exc:
            return CommandResult(None, "", "",
                                 error=self.sanitize(str(exc)))
        timed_out = False
        try:
            out, err = proc.communicate(timeout=allowance)
        except subprocess.TimeoutExpired:
            timed_out = True
            if os.name != "nt":
                try:
                    os.killpg(proc.pid, signal.SIGKILL)
                except ProcessLookupError:
                    pass
            else:
                proc.kill()
            out, err = proc.communicate()
        return CommandResult(proc.returncode, out or "", err or "", timed_out=timed_out)
    def git(self, *args: str, timeout: float = 5.0) -> CommandResult:
        result = self.run(self.git_args(*args), cwd=self.root, timeout=timeout, respect_budget=False)
        if result.error or result.timed_out or result.exit_code != 0:
            raise PreflightError(result.error or result.output or f"git {' '.join(args)} failed")
        return result
    def discover(self, snapshot: Path) -> None:
        self.snapshot = snapshot
        git_root = self.git("rev-parse", "--show-toplevel", timeout=2.0).stdout.strip()
        if Path(git_root).resolve() != self.root.resolve():
            raise PreflightError(f"run from repository root ({git_root})")
        self.baseline_sha = self.git("rev-parse", "--verify", f"{self.baseline_input}^{{commit}}", timeout=2.0).stdout.strip()
        self.head = self.git("rev-parse", "HEAD", timeout=2.0).stdout.strip()
        branch = self.run(["git", "symbolic-ref", "--short", "-q", "HEAD"], cwd=self.root, timeout=2.0)
        self.branch = branch.stdout.strip() if branch.exit_code == 0 else "detached"
        status = self.git("diff", "--cached", "--name-status", "-z", "--no-renames", "--diff-filter=ACDMRT", self.baseline_sha, "--", timeout=5.0).stdout
        fields = status.split("\0")
        self.index_status = {fields[i + 1]: fields[i] for i in range(0, len(fields) - 1, 2) if fields[i] and fields[i + 1]}
        self.changed = sorted(self.index_status)
        self.discover_filter_overrides()
        self.unstaged = [name for name in self.git("diff", "--name-only", "-z", "--", timeout=5.0).stdout.split("\0") if name]
        self.untracked = [name for name in self.git("ls-files", "-z", "--others", "--exclude-standard", timeout=5.0).stdout.split("\0") if name]
        self.tracked = self.git("ls-files", "-z", timeout=10.0).stdout.split("\0")
        self._state_before = self.workspace_digest()
        self.materialize_index()
    def materialize_index(self) -> None:
        assert self.snapshot is not None
        args = self.git_args("checkout-index", "--all", "--force", "--ignore-skip-worktree-bits",
                             f"--prefix={self.snapshot}{os.sep}")
        result = self.run(args, cwd=self.root, timeout=20.0, respect_budget=False,
                          extra_env={"GIT_CONFIG_GLOBAL": os.devnull, "GIT_CONFIG_NOSYSTEM": "1", "GIT_LFS_SKIP_SMUDGE": "1"})
        if result.error or result.timed_out or result.exit_code != 0:
            raise PreflightError("cannot materialize the staged index snapshot: " + (result.error or result.output))
    def workspace_digest(self) -> str:
        parts = [
            self.git("diff", "--cached", "--binary", "--no-ext-diff", self.baseline_sha, "--", timeout=15.0).stdout,
            self.git("diff", "--binary", "--no-ext-diff", "--", timeout=15.0).stdout,
            self.git("status", "--porcelain=v1", "-z", "--untracked-files=all", timeout=15.0).stdout,
        ]
        digest = hashlib.sha256("\0".join(parts).encode("utf-8", "replace"))
        for name in self.untracked:
            path = self.root / name
            if path.is_file():
                digest.update(name.encode("utf-8", "replace"))
                digest.update(path.read_bytes())
        return digest.hexdigest()
    def add(self, check_id: str, started: float, status: str, required: bool,
            summary: str, **kwargs: object) -> None:
        self.checks.append(Check(check_id, status, required, int((time.monotonic() - started) * 1000),
                                 summary, **kwargs))
    def parse_go_version(self) -> str:
        assert self.snapshot is not None
        path = self.snapshot / "backend/go.mod"
        if not path.is_file():
            raise PreflightError("backend/go.mod is missing")
        values = []
        for line in path.read_text(encoding="utf-8").splitlines():
            match = re.match(r"^\s*go\s+(\d+\.\d+(?:\.\d+)?)\s*(?://.*)?$", line)
            if match:
                values.append(match.group(1))
        if len(values) != 1:
            raise PreflightError("backend/go.mod must contain exactly one go directive")
        self.go_version = values[0]
        return self.go_version
    def check_toolchain_alignment(self) -> None:
        started = time.monotonic()
        errors: list[str] = []
        details: list[str] = []
        try:
            expected = self.parse_go_version()
            details.append(f"backend/go.mod go directive: {expected}")
        except (OSError, PreflightError) as exc:
            self.add("toolchain_alignment", started,
                     "fail", True, "cannot read the canonical Go version", details=[str(exc)])
            return
        docker_candidates = {name for name in self.tracked + self.changed
                             if Path(name).name.startswith("Dockerfile") or name.endswith(".Dockerfile")}
        images: list[tuple[str, int, str]] = []
        for name in sorted(docker_candidates):
            path = self.snapshot / name
            if not path.is_file():
                continue
            for number, line in enumerate(path.read_text(encoding="utf-8").splitlines(), 1):
                line = strip_comment(line)
                match = re.match(r"^\s*ARG\s+[A-Z0-9_]*GOLANG[A-Z0-9_]*=(golang(?::\S+)?)", line, re.I)
                if not match:
                    match = re.match(r"^\s*FROM\s+(?:--platform=\S+\s+)?(golang(?::\S+)?)(?:\s|$)", line, re.I)
                if match:
                    image = match.group(1).rstrip("\"")
                    images.append((name, number, image))
                    tagged = image.split("@", 1)[0]
                    if ":" not in tagged:
                        errors.append(f"{name}:{number}: Go build image {image} is not version-pinned")
                        continue
                    tag = tagged.split(":", 1)[1]
                    if tag != expected and not tag.startswith(expected + "-"):
                        errors.append(f"{name}:{number}: Go build image {image} != {expected}")
        if not images:
            errors.append("no Go build image declaration found in tracked/changed Dockerfiles")
        details.extend(f"{name}:{line}: {image}" for name, line, image in images)
        assertions: list[tuple[str, int, str]] = []
        consumers: list[str] = []
        for name in sorted(set(self.tracked + self.changed)):
            path = self.snapshot / name
            if not name.startswith(".github/workflows/") or path.suffix not in {".yml", ".yaml"} or not path.is_file():
                continue
            lines = [(number, strip_comment(line)) for number, line in enumerate(path.read_text(encoding="utf-8").splitlines(), 1)]
            if any(re.search(r"go-version-file:\s*backend/go\.mod\b", line) for _, line in lines):
                consumers.append(name)
            for number, line in lines:
                match = re.search(r"go\s+version\s*\|\s*grep\s+-q\s+['\"]go([^'\"]+)['\"]", line)
                if match:
                    assertions.append((name, number, match.group(1)))
                    if match.group(1) != expected:
                        errors.append(f"{name}:{number}: CI assertion go{match.group(1)} != go{expected}")
                match = re.search(r"^\s*go-version:\s*['\"]?([^'\"\s]+)", line)
                if match and match.group(1) != expected:
                    errors.append(f"{name}:{number}: literal setup-go version {match.group(1)} != {expected}")
        for name in sorted(REQUIRED_ASSERTION_WORKFLOWS):
            if name not in consumers:
                errors.append(f"{name}: required Go version consumer is missing")
            elif not any(item[0] == name for item in assertions):
                errors.append(f"{name}: consumes backend/go.mod but has no exact go version assertion")
        if not assertions:
            errors.append("no exact 'go version | grep -q' CI assertions found")
        details.append("go.mod consumers: " + (", ".join(consumers) if consumers else "none"))
        details.extend(f"{name}:{line}: assertion go{version}" for name, line, version in assertions)
        unasserted = sorted(set(consumers) - REQUIRED_ASSERTION_WORKFLOWS)
        if unasserted:
            details.append("go.mod consumers outside hard-assert set (informational): " + ", ".join(unasserted))
        self.add("toolchain_alignment", started,
                 "fail" if errors else "pass", True,
                 "declarations agree" if not errors else f"{len(errors)} declaration mismatch(es)",
                 details=details + errors)
    @staticmethod
    def frozen_install_is_enabled(lines: list[str]) -> bool:
        disabled = re.compile(r"^\s*(?:-\s+)?if:\s*(?:\$\{\{\s*)?(?:false|0|['\"]false['\"])(?:\s*\}\})?\s*$", re.I)
        disabled_flag = re.compile(r"--no-frozen-lockfile|--frozen-lockfile\s*=\s*(?:false|0|no)\b", re.I)
        for index, line in enumerate(lines):
            command = re.match(r"^(?P<indent>\s*)(?:-\s+)?run:\s*(?P<text>.*)$", line)
            if not command or not re.search(r"\bpnpm\s+install\b", command.group("text")):
                continue
            if disabled_flag.search(command.group("text")):
                continue
            if not re.search(r"(?:^|\s)--frozen-lockfile(?=\s|$)", command.group("text")):
                continue
            step_start = index
            marker_indent = len(command.group("indent"))
            if not line[marker_indent:].startswith("-"):
                for previous in range(index - 1, -1, -1):
                    candidate = lines[previous]
                    candidate_indent = len(candidate) - len(candidate.lstrip())
                    if re.match(r"^\s*-\s", candidate) and candidate_indent < marker_indent:
                        step_start, marker_indent = previous, candidate_indent
                        break
            step_end = len(lines)
            for following in range(index + 1, len(lines)):
                if lines[following].strip() and len(lines[following]) - len(lines[following].lstrip()) <= marker_indent:
                    step_end = following
                    break
            if any(disabled.match(candidate) for candidate in lines[step_start:step_end]):
                continue
            job_start = None
            for previous in range(step_start - 1, -1, -1):
                if re.match(r"^\s{2}[A-Za-z0-9_-]+:\s*$", lines[previous]):
                    job_start = previous
                    break
            if job_start is not None and any(
                    disabled.match(candidate) and 2 < len(candidate) - len(candidate.lstrip()) < marker_indent
                    for candidate in lines[job_start + 1:step_start]):
                continue
            return True
        return False
    def check_lockfile_contract(self) -> None:
        started = time.monotonic()
        errors: list[str] = []
        details: list[str] = []
        assert self.snapshot is not None
        required = ["backend/go.mod", "backend/go.sum", "frontend/package.json", "frontend/pnpm-lock.yaml"]
        for name in required:
            if (self.snapshot / name).is_file():
                details.append(f"present: {name}")
            else:
                errors.append(f"missing: {name}")
        workflow = self.snapshot / ".github/workflows/backend-ci.yml"
        if workflow.is_file():
            lines = [strip_comment(line) for line in workflow.read_text(encoding="utf-8").splitlines()]
            checks = [
                ("backend/go.sum cache wiring", any("cache-dependency-path: backend/go.sum" in line for line in lines)),
                ("frontend/pnpm-lock.yaml cache wiring", any("cache-dependency-path: frontend/pnpm-lock.yaml" in line for line in lines)),
                ("frozen pnpm install", self.frozen_install_is_enabled(lines)),
            ]
            for label, passed in checks:
                (details if passed else errors).append(("wired: " if passed else "missing CI wiring: ") + label)
        else:
            errors.append("missing: .github/workflows/backend-ci.yml")
        self.add("lockfile_contract", started,
                 "fail" if errors else "pass", True,
                 "lockfiles and CI wiring present" if not errors else f"{len(errors)} lockfile contract issue(s)",
                 details=details + errors)
    def local_go_version(self) -> tuple[str | None, Check]:
        if self._go_checked and self._go_check is not None:
            return self._go_found, self._go_check
        started = time.monotonic()
        go = shutil.which("go")
        result = self.run([go, "version"], timeout=2.0) if go else None
        problem = None
        found = None
        if result is None:
            problem = "go not found"
        elif result.timed_out:
            problem = "go version probe timed out after 2.0s"
        elif result.error:
            problem = result.error
        elif result.exit_code != 0:
            problem = f"go version probe exited {result.exit_code}: {result.output}"
        elif match := re.search(r"go\s+version\s+go(\d+\.\d+(?:\.\d+)?)", result.output):
            found = match.group(1)
        if found == self.go_version:
            check = Check("local_go", "pass", True, int((time.monotonic() - started) * 1000),
                          f"go{found} matches backend/go.mod")
        else:
            reason = problem or "unexpected go version output"
            check = Check("local_go", "incomplete", True, int((time.monotonic() - started) * 1000),
                          f"local go{found}" if found else "local Go version was not verified",
                          reason=reason,
                          follow_up=f"Install/select Go {self.go_version}, then run GOTOOLCHAIN=local go version")
        self.checks.append(check)
        self._go_checked, self._go_found, self._go_check = True, found, check
        return found, check
    def go_temp_env(self) -> dict[str, str]:
        assert self.snapshot is not None
        paths = {name: self.snapshot / name for name in (".preflight-go-cache", ".preflight-go-tmp", ".preflight-golangci-cache")}
        for path in paths.values():
            path.mkdir(exist_ok=True)
        return {"GOCACHE": str(paths[".preflight-go-cache"]), "GOTMPDIR": str(paths[".preflight-go-tmp"]),
                "GOLANGCI_LINT_CACHE": str(paths[".preflight-golangci-cache"])}
    def check_staged_snapshot(self) -> None:
        started = time.monotonic()
        pending = sorted(set(self.unstaged + self.untracked))
        if pending:
            self.add("staged_snapshot", started, "incomplete", True,
                     "staged index was checked, but worktree changes are not staged",
                     details=[f"not staged: {name}" for name in pending],
                     reason="a commit would not contain the current worktree versions of these paths",
                     follow_up="git add -- " + " ".join(pending))
        else:
            self.add("staged_snapshot", started, "pass", True, "index and worktree match")
    def check_changed_files(self) -> None:
        started = time.monotonic()
        assert self.snapshot is not None
        errors: list[str] = []
        details: list[str] = []
        missing_required: list[str] = []
        diff = self.run(["git", "diff", "--cached", "--check", "--no-ext-diff", self.baseline_sha, "--"], cwd=self.root, timeout=5.0)
        if diff.timed_out:
            missing_required.append("git diff --cached --check timed out")
        elif diff.exit_code != 0:
            if "trailing whitespace" in diff.output or "conflict marker" in diff.output or diff.stdout:
                errors.append(diff.output or "git diff --cached --check reported formatting errors")
            else:
                missing_required.append(diff.output or "git diff --cached --check failed")
        else:
            details.append("staged diff check: clean")
        for name, change in sorted(self.index_status.items()):
            if change == "D":
                continue
            path = self.snapshot / name
            try:
                data = path.read_bytes()
            except OSError as exc:
                missing_required.append(f"{name}: cannot read staged content: {exc}")
                continue
            if path.suffix not in TEXT_SUFFIXES:
                continue
            try:
                text = data.decode("utf-8")
            except UnicodeDecodeError as exc:
                errors.append(f"{name}: invalid UTF-8 at byte {exc.start}")
                continue
            try:
                if path.suffix == ".py":
                    ast.parse(text, filename=name)
                    details.append(f"staged Python syntax: {name}")
                elif path.suffix == ".json":
                    json.loads(text)
                    details.append(f"staged JSON parse: {name}")
            except SyntaxError as exc:
                errors.append(f"{name}:{exc.lineno}: Python syntax error: {exc.msg}")
            except json.JSONDecodeError as exc:
                errors.append(f"{name}:{exc.lineno}: JSON error: {exc.msg}")
        go_files = [name for name, change in self.index_status.items() if change != "D" and name.endswith(".go")]
        if go_files:
            if self.local_go_version()[0] != self.go_version:
                missing_required.append("gofmt skipped because the local Go toolchain does not match")
            elif not shutil.which("gofmt"):
                missing_required.append("gofmt not found")
            else:
                result = self.run(["gofmt", "-l", *go_files], cwd=self.snapshot, timeout=min(8.0, self.remaining()))
                if result.timed_out or result.error:
                    missing_required.append("gofmt could not complete: " + (result.error or "timeout"))
                elif result.exit_code != 0:
                    missing_required.append("gofmt failed without a formatting conclusion: " + result.output)
                elif result.stdout.strip():
                    errors.append("gofmt required for: " + ", ".join(result.stdout.splitlines()))
                else:
                    details.append(f"gofmt: {len(go_files)} changed Go file(s) clean")
        if not self.changed:
            details.append("no staged changes relative to baseline")
        self.add("changed_files", started,
                 "fail" if errors else ("incomplete" if missing_required else "pass"), True,
                 "changed-file formatting is clean" if not errors and not missing_required else "format check incomplete or failed",
                 details=details + errors + missing_required,
                 reason="; ".join(missing_required) or None,
                 follow_up="gofmt -l <changed-go-files>" if missing_required else None)
    def changed_package_args(self) -> list[str]:
        packages = set()
        for name in self.changed:
            if name.startswith("backend/") and name.endswith(".go"):
                directory = Path(name).parent.relative_to("backend")
                packages.add("./" + "." if str(directory) == "." else "./" + directory.as_posix())
        return sorted(packages)
    def expected_linter_version(self) -> str | None:
        assert self.snapshot is not None
        path = self.snapshot / ".github/workflows/backend-ci.yml"
        if not path.is_file():
            return None
        text = "\n".join(strip_comment(line) for line in path.read_text(encoding="utf-8").splitlines())
        match = re.search(r"golangci-lint-action@[^\s]+\s+with:.*?version:\s*['\"]?v?(\d+\.\d+\.\d+)",
                          text, re.S)
        return match.group(1) if match else None
    def check_go_lint_hints(self) -> None:
        started = time.monotonic()
        packages = self.changed_package_args()
        if not packages:
            self.add("go_lint_hints", started, "skipped", False,
                     "no changed backend Go package")
            return
        linter = shutil.which("golangci-lint")
        expected = self.expected_linter_version() or "the CI version"
        command = f"cd backend && golangci-lint run --timeout=60s {' '.join(packages)}"
        if self.local_go_version()[0] != self.go_version:
            self.add("go_lint_hints", started, "incomplete", True,
                     "local Go toolchain does not match backend/go.mod",
                     reason="golangci-lint would use the wrong compiler and may attempt a network toolchain download",
                     follow_up=f"Install/select Go {self.go_version}, then: {command}")
            return
        if not linter:
            self.add("go_lint_hints", started, "incomplete", True,
                     "golangci-lint not installed", reason="unused-code hints require the repository linter",
                     follow_up=command)
            return
        version = self.run([linter, "--version"], timeout=3.0)
        version_failure = None
        if version.timed_out:
            version_failure = "golangci-lint version probe timed out after 3.0s"
        elif version.error:
            version_failure = version.error
        elif version.exit_code != 0:
            version_failure = f"golangci-lint version probe exited {version.exit_code}: {version.output}"
        found_match = re.search(r"version\s+v?(\d+\.\d+\.\d+)", version.output) if not version_failure else None
        found = found_match.group(1) if found_match else None
        if version_failure or not found or (self.expected_linter_version() and found != expected):
            summary = ("golangci-lint version probe did not complete" if version_failure else
                       f"local golangci-lint {found or 'unknown'} does not match CI {expected}")
            self.add("go_lint_hints", started, "incomplete", True,
                     summary,
                     reason=version_failure or version.output or "version mismatch",
                     follow_up=f"Use golangci-lint v{expected}; {command}")
            return
        timeout = min(self.lint_timeout, self.remaining())
        assert self.snapshot is not None
        go_env = self.go_temp_env()
        go_env["GOFLAGS"] = "-mod=readonly"
        result = self.run([linter, "run", f"--timeout={max(1, int(timeout))}s", *packages], cwd=self.snapshot / "backend",
                          timeout=timeout + 1.0, extra_env=go_env)
        if result.timed_out:
            self.add("go_lint_hints", started, "incomplete", True,
                     f"lint exceeded {timeout:.1f}s budget", reason="slow static analysis did not finish",
                     follow_up=command, details=[result.output])
        elif result.exit_code == 0:
            self.add("go_lint_hints", started, "pass", True,
                     f"no lint hint in {len(packages)} affected package(s)", details=[result.output] if result.output else [])
        elif re.search(r"\.go:\d+:\d+:", result.output) or "(unused)" in result.output:
            self.add("go_lint_hints", started, "fail", True,
                     "golangci-lint reported affected-package hints", details=[result.output], follow_up=command)
        else:
            self.add("go_lint_hints", started, "incomplete", True,
                     "golangci-lint could not produce a result", reason=result.error or result.output,
                     follow_up=command)
    def check_dependency_locks(self) -> None:
        assert self.snapshot is not None
        started = time.monotonic()
        go_relevant = bool({"backend/go.mod", "backend/go.sum"} & set(self.changed))
        front_relevant = bool({"frontend/package.json", "frontend/pnpm-lock.yaml"} & set(self.changed))
        if not go_relevant and not front_relevant:
            self.add("dependency_locks", started, "skipped", False, "dependency manifests unchanged")
            return
        errors: list[str] = []
        unresolved: list[str] = []
        details: list[str] = []
        commands: list[str] = []
        if go_relevant:
            command = "cd backend && GOTOOLCHAIN=local GOPROXY=off go mod tidy -diff"
            commands.append(command)
            if self.local_go_version()[0] != self.go_version:
                unresolved.append("Go toolchain mismatch; go.mod/go.sum consistency not verified")
            else:
                result = self.run(["go", "mod", "tidy", "-diff"], cwd=self.snapshot / "backend",
                                  timeout=min(self.dependency_timeout, self.remaining()), extra_env=self.go_temp_env())
                if result.timed_out:
                    unresolved.append("go mod tidy -diff exceeded its time budget")
                elif result.exit_code == 0:
                    details.append("go.mod/go.sum require no offline tidy diff")
                elif result.stdout.strip():
                    errors.append("go mod tidy -diff proposes lockfile changes: " + result.output)
                else:
                    unresolved.append("offline Go dependency verification could not complete: " + (result.error or result.output))
        if front_relevant:
            command = "run frozen pnpm lock validation in a temporary copy of frontend package.json, pnpm-lock.yaml, and .npmrc"
            commands.append(command)
            pnpm = shutil.which("pnpm")
            if not pnpm:
                unresolved.append("pnpm not installed; package.json/pnpm-lock.yaml consistency not verified")
            else:
                temp_path = Path(tempfile.mkdtemp(prefix=".preflight-pnpm-", dir=self.snapshot))
                for name in ("package.json", "pnpm-lock.yaml", ".npmrc"):
                    source = self.snapshot / "frontend" / name
                    if source.is_file():
                        shutil.copy2(source, temp_path / name)
                (temp_path / "empty.npmrc").write_text("", encoding="utf-8")
                result = self.run([pnpm, "install", "--frozen-lockfile", "--lockfile-only", "--offline",
                                   "--ignore-scripts", "--ignore-pnpmfile", "--config.manage-package-manager-versions=false",
                                   f"--store-dir={temp_path / 'store'}", "--reporter=append-only"], cwd=temp_path,
                                  timeout=min(self.dependency_timeout, self.remaining()),
                                  extra_env={"PNPM_HOME": str(temp_path / "pnpm-home"), "npm_config_cache": str(temp_path / "cache"),
                                             "npm_config_userconfig": str(temp_path / "empty.npmrc"),
                                             "npm_config_globalconfig": str(temp_path / "empty.npmrc")})
                if result.timed_out:
                    unresolved.append("pnpm frozen-lockfile check exceeded its time budget")
                elif result.exit_code == 0:
                    details.append("package.json and pnpm-lock.yaml are consistent in an offline temp copy")
                elif any(signal in result.output for signal in PNPM_LOCK_ERRORS):
                    errors.append("pnpm reports package.json/lockfile drift: " + result.output)
                else:
                    unresolved.append("pnpm did not verify lock consistency: " + (result.error or result.output))
        status = "fail" if errors else ("incomplete" if unresolved else "pass")
        self.add("dependency_locks", started, status, True,
                 "dependency locks are consistent" if status == "pass" else "dependency verification failed or is incomplete",
                 details=details + errors + unresolved, reason="; ".join(unresolved) or None,
                 follow_up="; ".join(commands))
    def finalize(self) -> dict[str, object]:
        read_started = time.monotonic()
        after = self.workspace_digest()
        self.add("read_only", read_started, "pass" if after == self._state_before else "fail",
                 True, "workspace content unchanged" if after == self._state_before else "workspace content changed during preflight")
        for check in self.checks:
            check.summary = self.sanitize(check.summary)
            check.details = [self.sanitize(detail) for detail in check.details]
            if check.reason:
                check.reason = self.sanitize(check.reason)
            if check.follow_up:
                check.follow_up = self.sanitize(check.follow_up)
        failures = [check for check in self.checks if check.status == "fail"]
        incomplete = [check for check in self.checks if check.status == "incomplete" and check.required]
        if failures:
            status, exit_code = "fail", 1
        elif incomplete:
            status, exit_code = "incomplete", 2
        else:
            status, exit_code = "pass", 0
        counts = {name: sum(check.status == name for check in self.checks)
                  for name in ("pass", "fail", "incomplete", "skipped")}
        elapsed = time.monotonic() - self.started
        return {
            "schema_version": 1,
            "status": status,
            "exit_code": exit_code,
            "repository": {
                "branch": self.branch,
                "head": self.head,
                "baseline_input": self.baseline_input,
                "baseline_sha": self.baseline_sha,
                "changed_files": self.changed,
                "changed_file_status": self.index_status,
                "changed_file_count": len(self.changed),
                "unstaged_files": self.unstaged,
                "untracked_files": self.untracked,
            },
            "summary": {
                **counts,
                "required_incomplete": len(incomplete),
                "duration_ms": int(elapsed * 1000),
                "time_budget_s": self.budget,
            },
            "checks": [asdict(check) for check in self.checks],
            "coverage": {
                "scope": "static, offline checks of the staged index snapshot plus Go version/lockfile declarations",
                "remote_ci_not_run": REMOTE_CI,
                "limitations": [
                    "Go linter results are hints from the existing golangci-lint configuration, not a compile or full-CI conclusion.",
                    "All affected backend Go packages are linted in full, including packages whose only changed file was deleted; build tags and generated-code interactions may require remote CI.",
                    "The index snapshot is materialized in a temporary tree; unstaged or untracked worktree paths mark the result incomplete until staged.",
                    "Frontend ESLint/typecheck/Vitest and YAML parsing are not run by this local preflight; remote CI owns them.",
                    "Dependency/security scans and full unit, integration, race, image, and release checks remain remote CI responsibilities.",
                ],
            },
        }
def print_text(result: dict[str, object]) -> None:
    if "repository" not in result:
        print(f"Sub2API model-upgrade preflight: {str(result.get('status', 'incomplete')).upper()}")
        print(f"Error: {result.get('error', 'unknown repository discovery error')}")
        return
    repo = result["repository"]
    summary = result["summary"]
    print(f"Sub2API model-upgrade preflight: {str(result['status']).upper()}")
    print(f"Branch: {repo['branch']}  HEAD: {str(repo['head'])[:12]}")
    print(f"Baseline: {str(repo['baseline_sha'])[:12]}  Changed files: {repo['changed_file_count']}")
    print(f"Elapsed: {summary['duration_ms'] / 1000:.2f}s / budget {summary['time_budget_s']:.1f}s")
    print("Checks:")
    for check in result["checks"]:
        print(f"  [{check['status'].upper():10}] {check['check_id']}: {check['summary']} ({check['duration_ms']}ms)")
        for detail in check["details"]:
            for line in str(detail).splitlines()[:12]:
                print(f"              {line}")
        if check.get("reason"):
            print(f"              reason: {check['reason']}")
        if check.get("follow_up"):
            print(f"              follow-up: {check['follow_up']}")
    print(f"Summary: pass={summary['pass']} fail={summary['fail']} incomplete={summary['incomplete']} skipped={summary['skipped']}")
    print("Remote CI still owns:")
    for item in result["coverage"]["remote_ci_not_run"]:
        print(f"  - {item}")
    if result["status"] == "pass":
        print("Result: PASS (within the stated incremental static scope)")
    elif result["status"] == "incomplete":
        print("Result: INCOMPLETE (required checks were not verified; not green)")
    else:
        print("Result: FAIL")
def main(argv: Sequence[str] | None = None) -> int:
    parser = argparse.ArgumentParser(description="Offline incremental Sub2API model-upgrade preflight")
    parser.add_argument("--baseline", default="HEAD", help="local commit/ref to compare with the worktree (default: HEAD)")
    parser.add_argument("--json", action="store_true", help="emit machine-readable JSON only")
    parser.add_argument("--time-budget", type=float, default=DEFAULT_TIME_BUDGET, help="total wall-clock budget in seconds (default: 30)")
    parser.add_argument("--lint-timeout", type=float, default=DEFAULT_LINT_TIMEOUT, help="targeted lint budget in seconds (default: 20)")
    parser.add_argument("--dependency-timeout", type=float, default=DEFAULT_DEPENDENCY_TIMEOUT,
                        help="dependency consistency budget in seconds (default: 10)")
    args = parser.parse_args(argv)
    if args.time_budget <= 0 or args.lint_timeout <= 0 or args.dependency_timeout <= 0:
        parser.error("time budgets must be positive")
    try:
        cwd = Path.cwd()
        root_text = subprocess.check_output(["git", "rev-parse", "--show-toplevel"], cwd=cwd, text=True).strip()
        preflight = Preflight(Path(root_text), args.baseline, args.time_budget, args.lint_timeout, args.dependency_timeout)
        with tempfile.TemporaryDirectory(prefix="s2a-preflight-index-") as temp:
            preflight.discover(Path(temp))
            preflight.check_toolchain_alignment()
            preflight.check_lockfile_contract()
            preflight.check_changed_files()
            preflight.check_staged_snapshot()
            preflight.check_go_lint_hints()
            preflight.check_dependency_locks()
            result = preflight.finalize()
    except (PreflightError, OSError, UnicodeError, subprocess.SubprocessError) as exc:
        message = str(exc)
        try:
            message = message.replace(str(Path(root_text)), "<repo>").replace(str(Path.home()), "<home>")
        except NameError:
            pass
        result = {
            "schema_version": 1,
            "status": "incomplete",
            "exit_code": 2,
            "error": message,
            "coverage": {"scope": "repository discovery failed", "remote_ci_not_run": REMOTE_CI},
        }
    if args.json:
        print(json.dumps(result, ensure_ascii=False, indent=2, sort_keys=False))
    else:
        print_text(result)
    return int(result["exit_code"])
if __name__ == "__main__":
    raise SystemExit(main())
