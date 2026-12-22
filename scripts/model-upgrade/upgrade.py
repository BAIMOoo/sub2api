#!/usr/bin/env python3
"""Offline Sub2API Codex model-catalog comparison and acceptance aggregator."""

from __future__ import annotations

import argparse
import json
import re
import sys
from collections import defaultdict
from pathlib import Path
from typing import Any, Iterable

EXIT_OK = 0
EXIT_FAIL = 1
EXIT_UNVERIFIED = 2
EXIT_INPUT = 64
MAX_JSON_BYTES = 8 * 1024 * 1024
MAX_EVIDENCE_RECORDS = 10_000

CAPABILITY_FIELDS = tuple("""display_name minimal_client_version visibility supported_in_api use_responses_lite context_window max_context_window auto_compact_token_limit default_reasoning_level default_reasoning_summary supported_reasoning_levels input_modalities supports_parallel_tool_calls tool_mode prefer_websockets supports_search_tool supports_reasoning_summaries supports_reasoning_summary_parameter supports_reasoning_effort_updates apply_patch_tool_type web_search_tool_type multi_agent_version experimental_supported_tools priority upgrade""".split())
TOOL_FIELDS = set("""supports_parallel_tool_calls tool_mode multi_agent_version experimental_supported_tools""".split())
SAFE_NAME = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._:-]{0,127}$")
SAFE_ALIAS = re.compile(r"^[A-Za-z0-9][A-Za-z0-9._:/-]{0,127}$")
SAFE_CODE = re.compile(r"^[a-z][a-z0-9_]{0,63}$")
VERSION = re.compile(r"^(\d+)\.(\d+)\.(\d+)(?:[-+][0-9A-Za-z.-]+)?$")
STATUS_ZH = {"pass": "通过", "fail": "失败", "unverified": "未验证"}
class InputError(ValueError):
    """A local input or CLI usage error that should return EXIT_INPUT."""

class Parser(argparse.ArgumentParser):
    def error(self, message: str) -> None:
        raise InputError(message)

def _read_json(path: Path) -> Any:
    try:
        if path.stat().st_size > MAX_JSON_BYTES:
            raise InputError(f"{path.name} 超过 {MAX_JSON_BYTES} 字节限制")
        return json.loads(path.read_text(encoding="utf-8"))
    except FileNotFoundError as exc:
        raise InputError(f"找不到输入文件：{path}") from exc
    except IsADirectoryError as exc:
        raise InputError(f"输入不是文件：{path}") from exc
    except UnicodeDecodeError as exc:
        raise InputError(f"{path.name} 不是 UTF-8 文本") from exc
    except json.JSONDecodeError as exc:
        raise InputError(f"{path.name} JSON 无效：第 {exc.lineno} 行第 {exc.colno} 列") from exc
    except OSError as exc:
        raise InputError(f"无法读取 {path.name}：{exc.strerror or exc}") from exc

def _version_tuple(value: str, field: str) -> tuple[int, int, int]:
    match = VERSION.fullmatch(value.strip())
    if not match:
        raise InputError(f"{field} 不是受支持的版本号")
    return tuple(int(part) for part in match.groups())  # type: ignore[return-value]

def _safe_name(value: Any, field: str) -> str:
    if not isinstance(value, str) or not SAFE_NAME.fullmatch(value.strip()):
        raise InputError(f"{field} 必须是不含空白的简短标识")
    return value.strip()

def _safe_alias(value: Any, field: str) -> str:
    text = value.strip() if isinstance(value, str) else ""
    if not SAFE_ALIAS.fullmatch(text) or "//" in text or text.endswith("/") or ".." in text.split("/"):
        raise InputError(f"{field} 必须是安全的别名标识")
    return text

def _normalized(field: str, value: Any) -> Any:
    if field == "supported_reasoning_levels" and isinstance(value, list):
        levels = []
        for item in value:
            level = item.get("effort") if isinstance(item, dict) else item
            if isinstance(level, str):
                levels.append(level)
        return sorted(levels)
    if isinstance(value, list) and all(isinstance(item, str) for item in value):
        return sorted(value)
    if isinstance(value, dict):
        return {key: _normalized(key, item) for key, item in sorted(value.items())}
    return value

def load_catalog(raw_path: str) -> dict[str, Any]:
    path = Path(raw_path)
    if path.is_dir():
        files = sorted(path.glob("codex_*.json"))
        if not files:
            raise InputError(f"目录 {path} 中没有 codex_*.json")
    elif path.is_file():
        files = [path]
    else:
        raise InputError(f"找不到模型清单：{path}")

    models: dict[str, dict[str, Any]] = {}
    aliases: dict[str, str] = {}
    versions: set[str] = set()
    for file_path in files:
        payload = _read_json(file_path)
        if isinstance(payload, list):
            entries = payload
        elif isinstance(payload, dict) and isinstance(payload.get("models"), list):
            entries = payload["models"]
            for key in ("catalog_version", "client_version"):
                if key in payload:
                    value = payload[key]
                    if not isinstance(value, str) or not value.strip():
                        raise InputError(f"{file_path.name} 的 {key} 必须是非空字符串")
                    versions.add(value.strip())
            raw_aliases = payload.get("aliases", {})
            if not isinstance(raw_aliases, dict):
                raise InputError(f"{file_path.name} 的 aliases 必须是对象")
            for alias, target in raw_aliases.items():
                alias = _safe_alias(alias, "alias")
                target = _safe_alias(target, f"alias {alias} 的目标")
                if alias in aliases and aliases[alias] != target:
                    raise InputError(f"别名 {alias} 映射到多个目标")
                aliases[alias] = target
        elif isinstance(payload, dict) and "slug" in payload:
            entries = [payload]
        else:
            raise InputError(f"{file_path.name} 既不是模型描述，也不是含 models 数组的清单")

        for entry in entries:
            if not isinstance(entry, dict):
                raise InputError(f"{file_path.name} 的 models 条目必须是对象")
            slug = _safe_name(entry.get("slug"), f"{file_path.name} 的 slug")
            if slug in models:
                raise InputError(f"模型 slug 重复：{slug}")
            min_version = entry.get("minimal_client_version")
            if min_version is not None:
                if not isinstance(min_version, str):
                    raise InputError(f"{slug} 的 minimal_client_version 必须是字符串")
                _version_tuple(min_version, f"{slug} 的 minimal_client_version")
            models[slug] = entry

    if not models:
        raise InputError("模型清单没有有效模型")
    if len(versions) > 1:
        raise InputError("多个清单文件的 catalog/client version 不一致")
    catalog_version = next(iter(versions)) if versions else None
    if catalog_version:
        _version_tuple(catalog_version, "catalog/client version")
    return {
        "catalog_version": catalog_version,
        "models": models,
        "aliases": aliases,
    }

def _resolve_alias(alias: str, aliases: dict[str, str]) -> tuple[str | None, bool]:
    current = alias
    seen: set[str] = set()
    while current in aliases:
        if current in seen:
            return None, True
        seen.add(current)
        current = aliases[current]
    return current, False

def compare_catalogs(old: dict[str, Any], new: dict[str, Any], pinned: str | None) -> dict[str, Any]:
    old_models, new_models = old["models"], new["models"]
    added = sorted(set(new_models) - set(old_models))
    removed = sorted(set(old_models) - set(new_models))
    changed = []
    for slug in sorted(set(old_models) & set(new_models)):
        fields = []
        for field in CAPABILITY_FIELDS:
            before_missing = field not in old_models[slug]
            after_missing = field not in new_models[slug]
            before = _normalized(field, old_models[slug].get(field))
            after = _normalized(field, new_models[slug].get(field))
            if before_missing != after_missing or before != after:
                fields.append({
                    "field": field,
                    "old_present": not before_missing,
                    "new_present": not after_missing,
                    "old": before,
                    "new": after,
                })
        if fields:
            changed.append({"model": slug, "fields": fields})

    old_aliases, new_aliases = old["aliases"], new["aliases"]
    alias_added = [
        {"alias": alias, "target": new_aliases[alias]}
        for alias in sorted(set(new_aliases) - set(old_aliases))
    ]
    alias_removed = [
        {"alias": alias, "target": old_aliases[alias]}
        for alias in sorted(set(old_aliases) - set(new_aliases))
    ]
    alias_changed = [
        {"alias": alias, "old": old_aliases[alias], "new": new_aliases[alias]}
        for alias in sorted(set(old_aliases) & set(new_aliases))
        if old_aliases[alias] != new_aliases[alias]
    ]

    issues: list[dict[str, str]] = []
    seen_issues: set[tuple[str, str]] = set()

    def add_issue(code: str, subject: str, detail: str) -> None:
        key = (code, subject)
        if key not in seen_issues:
            seen_issues.add(key)
            issues.append({"code": code, "subject": subject, "detail": detail})

    for alias, target in sorted(new_aliases.items()):
        resolved, cycle = _resolve_alias(alias, new_aliases)
        if cycle:
            add_issue("alias_cycle", alias, "别名链存在循环")
        elif resolved not in new_models:
            add_issue("alias_target_missing", alias, f"别名目标 {target!r} 在解析后不存在")
        if alias in new_models and target != alias:
            add_issue("alias_shadows_model", alias, "别名与模型 slug 同名但目标不同")

    if pinned is not None:
        pinned_tuple = _version_tuple(pinned, "--pinned-version")
        for slug, model in sorted(new_models.items()):
            floor = model.get("minimal_client_version")
            if floor and pinned_tuple < _version_tuple(floor, f"{slug} minimal_client_version"):
                add_issue("pinned_version_too_old", slug, f"固定出口 {pinned} 低于模型最低版本 {floor}")

    catalog_version = new.get("catalog_version")
    if catalog_version:
        catalog_tuple = _version_tuple(catalog_version, "catalog/client version")
        for slug, model in sorted(new_models.items()):
            floor = model.get("minimal_client_version")
            if floor and catalog_tuple < _version_tuple(floor, f"{slug} minimal_client_version"):
                add_issue(
                    "catalog_version_below_model_minimum",
                    slug,
                    f"目录客户端版本 {catalog_version} 低于模型最低版本 {floor}",
                )

    return {
        "catalog_counts": {"old_models": len(old_models), "new_models": len(new_models), "old_aliases": len(old_aliases), "new_aliases": len(new_aliases)},
        "catalog_versions": {"old": old.get("catalog_version"), "new": new.get("catalog_version")},
        "added": added,
        "removed": removed,
        "changed": changed,
        "aliases": {"added": alias_added, "removed": alias_removed, "changed": alias_changed},
        "issues": issues,
    }

def _commands(fixture_version: str) -> dict[str, str]:
    major, minor, _ = _version_tuple(fixture_version, "--fixture-version")
    number = f"{major}{minor:03d}"
    go_test = "cd backend && GOMAXPROCS=1 go test -tags=unit -p 1 -parallel 1 -run"
    http_test = "^TestCodex0179(HTTP|Isolation)$" if number == "0179" else f"TestCodex{number}HTTPWireReference"
    tls_test = "^TestCodex0179TLSInterop$" if number == "0179" else f"TestCodex{number}ClientHelloMatchesNativeReference"
    return {
        "version_floor": f"{go_test} 'TestCodexPinnedEgressVersionMeetsBundledMinimalClientVersions' ./internal/service",
        "alias_mapping": f"{go_test} 'TestBundledCodexMinimalClientVersionAliases' ./internal/pkg/openai",
        "wire_layouts": f"{go_test} 'TestForward_CodexExec{number:0>4}NativeWireLayouts' ./internal/service",
        "http_reference": f"{go_test} '{http_test}' ./internal/service",
        "tls_reference": f"{go_test} '{tls_test}' ./internal/pkg/tlsfingerprint",
    }

def interface_cases(comparison: dict[str, Any], new: dict[str, Any], fixture_version: str) -> list[dict[str, Any]]:
    commands = _commands(fixture_version)
    cases: dict[tuple[str, str], dict[str, Any]] = {}

    def add(model: str, scenario: str, reason: str, entry_key: str | None) -> None:
        key = (model, scenario)
        if key not in cases:
            cases[key] = {
                "id": f"{model}/{scenario}",
                "model": model,
                "scenario": scenario,
                "reason": reason,
                "offline_entry": commands[entry_key] if entry_key else None,
            }

    for slug in comparison["added"]:
        add(slug, "responses_standard", "新增模型的标准 Responses 基线", "wire_layouts")
        if new["models"][slug].get("use_responses_lite") is True:
            add(slug, "responses_lite", "新增模型声明使用 Responses Lite", "wire_layouts")
        add(slug, "responses_compact", "新增模型必须验证 Compact V2", "wire_layouts")

    for item in comparison["changed"]:
        slug = item["model"]
        fields = {change["field"] for change in item["fields"]}
        if "input_modalities" in fields:
            add(slug, "input_image", "输入模态发生变化，核对图片输入", None)
        if "supported_reasoning_levels" in fields or "default_reasoning_level" in fields:
            add(slug, "reasoning_effort", "推理等级能力发生变化", None)
        if fields & TOOL_FIELDS:
            add(slug, "tool_continuation", "工具能力或模式发生变化", None)
        if "supports_search_tool" in fields or "web_search_tool_type" in fields:
            add(slug, "web_search", "搜索工具能力发生变化", None)
        if "use_responses_lite" in fields:
            add(slug, "responses_lite", "Responses Lite 声明发生变化", "wire_layouts")
        if fields & {"context_window", "max_context_window", "auto_compact_token_limit"}:
            add(slug, "long_context", "上下文或压缩阈值发生变化", None)
        if not (fields & TOOL_FIELDS or "input_modalities" in fields or "supported_reasoning_levels" in fields
                or "default_reasoning_level" in fields or "supports_search_tool" in fields or "web_search_tool_type" in fields
                or "use_responses_lite" in fields or fields & {"context_window", "max_context_window", "auto_compact_token_limit"}):
            add(slug, "responses_standard", "模型描述字段发生变化", "wire_layouts")

    return [cases[key] for key in sorted(cases)]

def pre_release_checklist(comparison: dict[str, Any], fixture_version: str) -> list[dict[str, str]]:
    commands = _commands(fixture_version)
    items = [
        {"id": "catalog_import", "kind": "completed", "requirement": "本地模型清单结构、slug 与版本号已校验"},
        {"id": "version_floor", "kind": "command", "requirement": "固定出口版本不低于所有模型最低版本", "command": commands["version_floor"]},
        {"id": "wire_layouts", "kind": "command", "requirement": f"复用 {fixture_version} Standard/Lite/Compact 离线夹具", "command": commands["wire_layouts"]},
        {"id": "http_reference", "kind": "command", "requirement": f"复用 {fixture_version} HTTP 报文参考测试", "command": commands["http_reference"]},
        {"id": "tls_reference", "kind": "command", "requirement": f"复用 {fixture_version} Linux TLS 离线回归", "command": commands["tls_reference"]},
        {"id": "alias_mapping", "kind": "command", "requirement": "核对本地努力级别、日期与 Compact 别名映射", "command": commands["alias_mapping"]},
    ]
    items.extend(
        {"id": f"removed_reference:{slug}", "kind": "command", "requirement": f"确认仓库内没有残留模型引用：{slug}", "command": f"rg -n --fixed-strings -- {slug} backend frontend"}
        for slug in comparison["removed"]
    )
    items.extend([
        {"id": "live_account_matrix", "kind": "manual", "requirement": "按模型、阶段、场景逐个账户验证；缺失账户或 Compact 证据必须保持未验证"},
        {"id": "release_gate", "kind": "manual", "requirement": "真实供应商、合入、发布与生产验收需所有者另行授权"},
    ])
    return items

def _validate_string_list(value: Any, field: str) -> list[str]:
    if not isinstance(value, list) or not value:
        raise InputError(f"{field} 必须是非空数组")
    result = []
    for index, item in enumerate(value):
        if not isinstance(item, str) or not item.strip():
            raise InputError(f"{field}[{index}] 只能是非空字符串")
        item = item.strip()
        if not SAFE_NAME.fullmatch(item):
            raise InputError(f"{field}[{index}] 含不受支持的标识")
        result.append(item)
    if len(result) != len(set(result)):
        raise InputError(f"{field} 不能重复")
    return result

def load_evidence(raw_path: str) -> dict[str, Any]:
    payload = _read_json(Path(raw_path))
    if not isinstance(payload, dict):
        raise InputError("验收证据顶层必须是对象")
    allowed = {"schema", "expected_accounts", "expectations", "observations"}
    unknown = sorted(set(payload) - allowed)
    if unknown:
        raise InputError("验收证据含未知顶层字段：" + ", ".join(unknown))
    if payload.get("schema") != 1:
        raise InputError("验收证据 schema 必须为 1")
    accounts = _validate_string_list(payload.get("expected_accounts"), "expected_accounts")
    expectations = payload.get("expectations")
    observations = payload.get("observations")
    if not isinstance(expectations, list) or not isinstance(observations, list):
        raise InputError("expectations 和 observations 必须是数组")
    if len(expectations) + len(observations) > MAX_EVIDENCE_RECORDS:
        raise InputError("验收证据记录数超过限制")

    normalized_expectations = []
    seen: set[tuple[str, str, str]] = set()
    for index, item in enumerate(expectations):
        label = f"expectations[{index}]"
        if not isinstance(item, dict):
            raise InputError(f"{label} 必须是对象")
        unknown = sorted(set(item) - {"stage", "model", "scenarios", "accounts"})
        if unknown:
            raise InputError(f"{label} 含未知字段：" + ", ".join(unknown))
        stage = _safe_name(item.get("stage"), f"{label}.stage")
        model = _safe_name(item.get("model"), f"{label}.model")
        scenarios = _validate_string_list(item.get("scenarios"), f"{label}.scenarios")
        expected = _validate_string_list(item.get("accounts", accounts), f"{label}.accounts")
        if not set(expected) <= set(accounts):
            raise InputError(f"{label}.accounts 必须来自 expected_accounts")
        for scenario in scenarios:
            key = (stage, model, scenario)
            if key in seen:
                raise InputError(f"重复的预期覆盖：{stage}/{model}/{scenario}")
            seen.add(key)
            normalized_expectations.append({"stage": stage, "model": model, "scenario": scenario, "accounts": expected})

    normalized_observations = []
    for index, item in enumerate(observations):
        label = f"observations[{index}]"
        if not isinstance(item, dict):
            raise InputError(f"{label} 必须是对象")
        unknown = sorted(set(item) - {"stage", "model", "scenario", "account", "result", "reason_code"})
        if unknown:
            raise InputError(f"{label} 含未知字段：" + ", ".join(unknown))
        result = item.get("result")
        if result not in {"pass", "fail", "unverified"}:
            raise InputError(f"{label}.result 只能是 pass、fail 或 unverified")
        reason_code = item.get("reason_code")
        if reason_code is not None and (not isinstance(reason_code, str) or not SAFE_CODE.fullmatch(reason_code)):
            raise InputError(f"{label}.reason_code 必须是小写蛇形标识")
        normalized_observations.append({
            "stage": _safe_name(item.get("stage"), f"{label}.stage"), "model": _safe_name(item.get("model"), f"{label}.model"),
            "scenario": _safe_name(item.get("scenario"), f"{label}.scenario"), "account": _safe_name(item.get("account"), f"{label}.account"),
            "result": result, "reason_code": reason_code,
        })
    return {"expected_accounts": accounts, "expectations": normalized_expectations, "observations": normalized_observations}

def _rollup(rows: list[dict[str, Any]]) -> str:
    return "fail" if any(row["status"] == "fail" for row in rows) else "unverified" if any(row["status"] == "unverified" for row in rows) else "pass"

def analyze_evidence(evidence: dict[str, Any] | None, cases: list[dict[str, Any]], known_models: set[str]) -> dict[str, Any]:
    generated = {(case["model"], case["scenario"]) for case in cases}
    if evidence is None:
        gaps = [{"code": "missing_expectation", "model": model, "scenario": scenario} for model, scenario in sorted(generated)]
        return {"status": "unverified" if gaps else "pass", "summary": {"pass": 0, "fail": 0, "unverified": len(gaps), "expected_cells": 0, "observed_attempts": 0, "missing_accounts": 0, "additional_scenarios": 0}, "stages": [], "coverage_gaps": gaps, "missing_accounts": [], "additional_expectations": [], "findings": gaps}
    expected = {(item["stage"], item["model"], item["scenario"]): item["accounts"] for item in evidence["expectations"]}
    expected_pairs = {(model, scenario) for _, model, scenario in expected}
    missing = [{"code": "missing_expectation", "model": model, "scenario": scenario} for model, scenario in sorted(generated - expected_pairs)]
    additional_expectations = [
        {"stage": stage, "model": model, "scenario": scenario}
        for stage, model, scenario in sorted({key for key in expected if (key[1], key[2]) not in generated and key[1] in known_models})
    ]
    unknown_model_expectations = [
        {"code": "unknown_model_expectation", "stage": stage, "model": model, "scenario": scenario}
        for stage, model, scenario in sorted({key for key in expected if (key[1], key[2]) not in generated and key[1] not in known_models})
    ]
    covered_accounts = {account for item in evidence["expectations"] for account in item["accounts"]}
    missing_accounts = [
        {"code": "missing_account_expectation", "account": account}
        for account in sorted(set(evidence["expected_accounts"]) - covered_accounts)
    ]
    observations: dict[tuple[str, str, str, str], list[dict[str, Any]]] = defaultdict(list)
    for item in evidence["observations"]:
        observations[(item["stage"], item["model"], item["scenario"], item["account"])].append(item)
    unexpected = []
    for (stage, model, scenario, account), rows in sorted(observations.items()):
        key = (stage, model, scenario)
        if key not in expected or account not in expected[key]:
            unexpected.append({"code": "observation_without_expectation" if key not in expected else "unexpected_account",
                               "stage": stage, "model": model, "scenario": scenario, "account": account,
                               "result": "fail" if any(row["result"] == "fail" for row in rows) else "unverified"})
    grouped: dict[str, dict[str, dict[str, list[dict[str, Any]]]]] = defaultdict(lambda: defaultdict(lambda: defaultdict(list)))
    for (stage, model, scenario), accounts in sorted(expected.items()):
        for account in accounts:
            rows = observations.get((stage, model, scenario, account), [])
            results = {row["result"] for row in rows}
            status = "fail" if "fail" in results else "unverified" if "unverified" in results or not rows else "pass"
            codes = sorted({row["reason_code"] for row in rows if row["reason_code"]}) or (["missing_observation"] if not rows else [])
            grouped[stage][model][scenario].append({"account": account, "status": status, "observations": len(rows), "reason_codes": codes})
    stages, counts = [], {"pass": 0, "fail": 0, "unverified": 0}
    for stage in sorted(grouped):
        models = []
        for model in sorted(grouped[stage]):
            scenarios = []
            for scenario in sorted(grouped[stage][model]):
                cells = grouped[stage][model][scenario]
                for cell in cells:
                    counts[cell["status"]] += 1
                scenarios.append({"scenario": scenario, "status": _rollup(cells), "expected_accounts": [cell["account"] for cell in cells],
                                  "observed_accounts": sorted({item["account"] for item in evidence["observations"]
                                                               if (item["stage"], item["model"], item["scenario"]) == (stage, model, scenario)}),
                                  "passed_accounts": [cell["account"] for cell in cells if cell["status"] == "pass"], "accounts": cells})
            models.append({"model": model, "status": _rollup(scenarios), "scenarios": scenarios})
        stages.append({"stage": stage, "status": _rollup(models), "models": models})
    findings = missing + missing_accounts + unknown_model_expectations + unexpected
    status = "fail" if counts["fail"] or any(item["result"] == "fail" for item in unexpected) else "unverified" if counts["unverified"] or findings else "pass"
    return {"status": status, "summary": {**counts, "expected_cells": sum(counts.values()), "observed_attempts": sum(map(len, observations.values())), "missing_accounts": len(missing_accounts), "additional_scenarios": len(additional_expectations)},
            "stages": stages, "coverage_gaps": missing, "missing_accounts": missing_accounts, "additional_expectations": additional_expectations, "findings": findings}

def _display(value: Any) -> str:
    return value if isinstance(value, str) else json.dumps(value, ensure_ascii=False, sort_keys=True, separators=(",", ":"))

def _print_comparison(result: dict[str, Any], new: dict[str, Any], cases: list[dict[str, Any]], checklist: list[dict[str, str]]) -> None:
    versions = result["catalog_versions"]
    print("Sub2API 模型升级离线对比")
    print(f"目录版本：{versions['old'] or '未提供'} -> {versions['new'] or '未提供'}")
    print(f"模型数量：{len(new['models'])}；别名数量：{len(new['aliases'])}")
    print("\n变更")
    print("新增：" + (", ".join(result["added"]) or "无"))
    print("删除：" + (", ".join(result["removed"]) or "无"))
    if result["changed"]:
        for item in result["changed"]:
            print(f"~ {item['model']}")
            for change in item["fields"]:
                old = _display(change["old"]) if change["old_present"] else "<未提供>"
                new_value = _display(change["new"]) if change["new_present"] else "<未提供>"
                print(f"  {change['field']}: {old} -> {new_value}")
    else:
        print("能力字段变化：无")
    aliases = result["aliases"]
    if aliases["added"] or aliases["removed"] or aliases["changed"]:
        print("别名变化：")
        for item in aliases["added"]:
            print(f"  + {item['alias']} -> {item['target']}")
        for item in aliases["removed"]:
            print(f"  - {item['alias']} -> {item['target']}")
        for item in aliases["changed"]:
            print(f"  ~ {item['alias']}: {item['old']} -> {item['new']}")
    else:
        print("别名变化：无")
    print("本地一致性：" + ("通过" if not result["issues"] else f"{len(result['issues'])} 项问题"))
    for issue in result["issues"]:
        print(f"  ! {issue['code']} / {issue['subject']}: {issue['detail']}")
    print("\n最小接口用例")
    if not cases:
        print("无模型级新增用例。")
    for case in cases:
        entry = case["offline_entry"] or "需现有定向测试或另行授权的供应商场景"
        print(f"- {case['model']} / {case['scenario']}：{case['reason']}")
        print(f"  入口：{entry}")
    print("\n发布前检查单")
    for item in checklist:
        marker = "[x]" if item["kind"] == "completed" else "[ ]"
        print(f"{marker} {item['id']}：{item['requirement']}")
        if item["kind"] == "command":
            print(f"    {item['command']}")
        elif item["kind"] == "manual":
            print("    需人工或后续授权，本工具不执行。")

def _print_acceptance(acceptance: dict[str, Any]) -> None:
    print("\n验收证据汇总")
    print("证据矩阵结论：" + STATUS_ZH[acceptance["status"]])
    summary = acceptance["summary"]
    print(f"矩阵：通过 {summary['pass']}；失败 {summary['fail']}；未验证 {summary['unverified']}；观察次数 {summary['observed_attempts']}；缺失计划账号 {summary['missing_accounts']}；额外场景 {summary['additional_scenarios']}")
    for stage in acceptance["stages"]:
        print(f"\n阶段 {stage['stage']}：{STATUS_ZH[stage['status']]}")
        for model in stage["models"]:
            print(f"  模型 {model['model']}：{STATUS_ZH[model['status']]}")
            for scenario in model["scenarios"]:
                print(f"    场景 {scenario['scenario']}：{STATUS_ZH[scenario['status']]}；预期账号 {', '.join(scenario['expected_accounts'])}；实际观察 {', '.join(scenario['observed_accounts']) or '无'}")
                for cell in scenario["accounts"]:
                    codes = ("；" + ", ".join(cell["reason_codes"])) if cell["reason_codes"] else ""
                    print(f"      {cell['account']}：{STATUS_ZH[cell['status']]}，观察 {cell['observations']} 次{codes}")
    if acceptance["coverage_gaps"]:
        print("\n覆盖缺口")
        for gap in acceptance["coverage_gaps"]:
            print(f"- {gap['model']} / {gap['scenario']}：缺少预期覆盖")
    if acceptance["findings"]:
        print("\n发现")
        for finding in acceptance["findings"]:
            print("- " + _display(finding))
    print("\n边界：本工具只读本地输入，不执行输入或清单中的命令，不联网，不访问真实账号；通过仅代表已提供证据覆盖的本地矩阵，不代表已获发布授权。")

def _json_error(exc: InputError, as_json: bool) -> None:
    if as_json:
        print(json.dumps({"status": "error", "exit_code": EXIT_INPUT, "error": {"code": "input_error", "message": str(exc)}}, ensure_ascii=False, sort_keys=True), file=sys.stderr)
    else:
        print(f"输入错误：{exc}", file=sys.stderr)

def run_cli(argv: Iterable[str] | None = None) -> int:
    parser = Parser(description="Sub2API 模型清单离线对比与升级验收汇总")
    subparsers = parser.add_subparsers(dest="command", required=True, parser_class=Parser)

    def add_common(subparser: Parser) -> None:
        subparser.add_argument("--old", required=True, help="旧模型清单文件或 codex_*.json 目录")
        subparser.add_argument("--new", required=True, help="新模型清单文件或 codex_*.json 目录")
        subparser.add_argument("--pinned-version", help="当前固定出口版本，例如 0.179.0")
        subparser.add_argument("--fixture-version", default="0.179.0", help="已有离线夹具版本，默认 0.179.0")
        subparser.add_argument("--format", choices=("human", "json"), default="human")

    compare = subparsers.add_parser("compare", help="只比较清单并生成用例与检查单")
    add_common(compare)
    report = subparsers.add_parser("report", help="比较清单并汇总脱敏验收证据")
    add_common(report)
    report.add_argument("--evidence", help="脱敏验收证据 JSON；省略时变更模型保持未验证")

    raw_argv = list(argv) if argv is not None else sys.argv[1:]
    as_json = "--format=json" in raw_argv or ("--format" in raw_argv and raw_argv.index("--format") + 1 < len(raw_argv) and raw_argv[raw_argv.index("--format") + 1] == "json")
    try:
        args = parser.parse_args(raw_argv)
        as_json = args.format == "json"
        _version_tuple(args.fixture_version, "--fixture-version")
        old = load_catalog(args.old)
        new = load_catalog(args.new)
        comparison = compare_catalogs(old, new, args.pinned_version)
        cases = interface_cases(comparison, new, args.fixture_version)
        checklist = pre_release_checklist(comparison, args.fixture_version)
        output: dict[str, Any] = {
            "tool": "sub2api-model-upgrade",
            "mode": args.command,
            "comparison": comparison,
            "interface_cases": cases,
            "pre_release_checklist": checklist,
            "boundaries": [
                "read_only_local_inputs",
                "does_not_execute_input_commands",
                "does_not_use_network_or_real_accounts",
                "pass_is_not_release_authorization",
            ],
        }
        exit_code = EXIT_FAIL if comparison["issues"] else EXIT_OK
        if args.command == "report":
            evidence = load_evidence(args.evidence) if args.evidence is not None else None
            acceptance = analyze_evidence(evidence, cases, set(new["models"]))
            output["acceptance"] = acceptance
            exit_code = EXIT_FAIL if comparison["issues"] else {"pass": EXIT_OK, "fail": EXIT_FAIL, "unverified": EXIT_UNVERIFIED}[acceptance["status"]]
        output.update(status={EXIT_OK: "pass", EXIT_FAIL: "fail", EXIT_UNVERIFIED: "unverified"}[exit_code], exit_code=exit_code)
        if args.format == "json":
            print(json.dumps(output, ensure_ascii=False, indent=2, sort_keys=True))
        else:
            print(f"总结论：{STATUS_ZH[output['status']]}")
            _print_comparison(comparison, new, cases, checklist)
            if args.command == "report":
                _print_acceptance(output["acceptance"])
        return exit_code
    except InputError as exc:
        _json_error(exc, as_json)
        return EXIT_INPUT

if __name__ == "__main__":
    raise SystemExit(run_cli())
