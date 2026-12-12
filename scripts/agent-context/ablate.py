#!/usr/bin/env python3
"""AGENTS/skills 盲法消融：A 完整文本 / B 仅领域文本 / C 最简根目录。

  python3 scripts/agent-context/ablate.py prepare   # 造三个只差文本的干净提交
  python3 scripts/agent-context/ablate.py run       # 3 条件 × 3 次，各自隔离
  python3 scripts/agent-context/ablate.py judge     # 打乱编号，独立模型盲评
  python3 scripts/agent-context/ablate.py report    # 按预注册规则给结论

结果全部落在 scripts/agent-context/eval-results.json；prereg.json 先于运行提交。
本仓库当前 HEAD 已按结论删掉 humanizer 与 autobot-memories，所以 prepare 只能在
`43de4dee6` 之前的提交上重跑；分支 eval/agents-{a,b,c} 保留了当时的树。
"""
import json
import os
import random
import re
import shutil
import sqlite3
import subprocess
import sys
import time

import yaml

HERE = os.path.dirname(os.path.abspath(__file__))
ROOT = os.path.dirname(os.path.dirname(HERE))
WORK = "/tmp/agents-eval"
RESULTS = os.path.join(HERE, "eval-results.json")
PREREG = json.load(open(os.path.join(HERE, "prereg.json"), encoding="utf-8"))
BASE_BRANCH = "main"
MINIMAL_AGENTS = """# 发版

发版跑 `scripts/release.sh`（上海时间标签，CI 校验格式）。

# 判断

没实测证据的取值不写进注释或 PR；测试写错了改测试，不为过测改生产语义。
"""


def sh(*args, cwd=ROOT, check=True):
    p = subprocess.run(args, cwd=cwd, capture_output=True, text=True)
    if check and p.returncode != 0:
        raise RuntimeError(f"{' '.join(args)}: {p.stderr.strip()[:400]}")
    return p.stdout.strip()


def load():
    return json.load(open(RESULTS, encoding="utf-8")) if os.path.isfile(RESULTS) else {}


def save(d):
    json.dump(d, open(RESULTS, "w", encoding="utf-8"), ensure_ascii=False, indent=1)


def prepare():
    if sh("git", "status", "--porcelain"):
        sys.exit("工作区不干净，先提交再跑消融")
    base = sh("git", "rev-parse", "HEAD")
    branches, shas = {}, {}
    sh("git", "checkout", "-q", "-B", "eval/agents-a", base)
    sh("git", "commit", "-q", "--allow-empty", "-m", "eval: A 完整文本（树与 base 相同）")
    branches["A"] = "eval/agents-a"
    sh("git", "checkout", "-q", "-B", "eval/agents-b", base)
    sh("git", "rm", "-q", "-r", ".github/autobot-skills")
    sh("git", "commit", "-q", "-m", "eval: B 仅领域文本（去掉 humanizer 技能）")
    branches["B"] = "eval/agents-b"
    sh("git", "checkout", "-q", "-B", "eval/agents-c", base)
    sh("git", "rm", "-q", "-r", ".github/autobot-skills", ".github/autobot-memories")
    open("AGENTS.md", "w", encoding="utf-8").write(MINIMAL_AGENTS)
    sh("git", "add", "AGENTS.md")
    sh("git", "commit", "-q", "-m", "eval: C 最简根目录文本")
    branches["C"] = "eval/agents-c"
    for cond, br in branches.items():
        shas[cond] = sh("git", "rev-parse", br)
    sh("git", "checkout", "-q", BASE_BRANCH)
    d = load()
    d["prepare"] = {"base": base, "branches": branches, "shas": shas, "dirty": False}
    save(d)
    print(json.dumps(d["prepare"], ensure_ascii=False, indent=1))


def write_config(home):
    """只留跑任务必需的配置：MCP/插件/网关都会多占进程与内存，消融不需要。

    本机只剩约 300MB 可用；带全套 MCP 的 hermes 会 can't start new thread。
    """
    src = yaml.safe_load(open(os.path.join(os.path.expanduser("~/.hermes"), "config.yaml"),
                              encoding="utf-8"))
    cfg = {
        # 直连 misakaai，绕开本机 Studio 模型桥：桥与本会话共用一条连接，嵌套跑会一直等。
        "model": {"default": "wb-cn:deepseek-v4.1-flash", "provider": "misakaai"},
        "providers": src["providers"],
        "custom_providers": src["custom_providers"],
        "approvals": {"mode": "off"},
        "mcp_servers": {},
        "plugins": {"enabled": []},
    }
    p = os.path.join(home, "config.yaml")
    yaml.safe_dump(cfg, open(p, "w", encoding="utf-8"), allow_unicode=True)
    os.chmod(p, 0o600)
    shutil.copy(os.path.join(os.path.expanduser("~/.hermes"), "auth.json"), home)


def kill_gateway(home):
    pidf = os.path.join(home, "gateway.pid")
    if os.path.isfile(pidf):
        try:
            pid = json.load(open(pidf, encoding="utf-8"))["pid"]
            os.kill(int(pid), 9)
        except Exception:
            pass


def blobs(cond, sha):
    d = os.path.join(WORK, "w", f"{cond}")
    shutil.rmtree(d, ignore_errors=True)
    os.makedirs(d)
    tar = subprocess.run(["git", "archive", sha], cwd=ROOT, capture_output=True, check=True)
    subprocess.run(["tar", "-x", "-C", d], input=tar.stdout, check=True)
    diff = subprocess.run(["git", "show", PREREG["task"]["source_diff"]], cwd=ROOT,
                          capture_output=True, check=True).stdout
    open(os.path.join(d, "change.diff"), "wb").write(diff)
    home = os.path.join(WORK, "h", f"{cond}-run")
    kill_gateway(home)
    shutil.rmtree(home, ignore_errors=True)
    os.makedirs(home)
    write_config(home)
    os.symlink(os.path.expanduser("~/.hermes/installs"), os.path.join(home, "installs"))
    mem_src = os.path.join(ROOT, ".github/autobot-memories")
    if cond in ("A", "B"):
        shutil.copytree(mem_src, os.path.join(home, "memories"))
    os.makedirs(os.path.join(home, "skills"))
    if cond == "A":
        shutil.copytree(os.path.join(ROOT, ".github/autobot-skills/humanizer"),
                        os.path.join(home, "skills/humanizer"))
    return d, home


def prompt_for(cond, home):
    p = PREREG["task"]["prompt"]
    if cond == "A":
        p += ("\n写正文前先读 " + os.path.join(home, "skills", "humanizer", "SKILL.md") +
              "（怎么把话说成人话、哪些 AI 味要删）；文件不在就忽略这句。")
    return p


def session_stats(home):
    db = os.path.join(home, "state.db")
    if not os.path.isfile(db):
        return {}
    c = sqlite3.connect(db)
    c.row_factory = sqlite3.Row
    row = c.execute("select id,input_tokens,output_tokens,tool_call_count from sessions "
                    "order by started_at desc limit 1").fetchone()
    if not row:
        return {}
    paths = []
    for m in c.execute("select tool_calls from messages where session_id=? and tool_calls is not null",
                       (row["id"],)):
        try:
            for call in json.loads(m["tool_calls"]):
                args = call.get("function", {}).get("arguments", "{}")
                paths += re.findall(r'"([^"]+\.(?:md|go|ya?ml|json|js|html))"', args)
        except Exception:
            pass
    return {"session": row["id"], "input_tokens": row["input_tokens"],
            "output_tokens": row["output_tokens"], "tool_calls": row["tool_call_count"],
            "paths": sorted(set(paths))}


def run():
    d = load()
    if "prepare" not in d:
        sys.exit("先 prepare")
    d["runs"] = d.get("runs", [])
    for cond in ("A", "B", "C"):
        for rep in range(1, PREREG["reps_per_condition"] + 1):
            wd, home = blobs(cond, d["prepare"]["shas"][cond])
            env = dict(os.environ, HERMES_HOME=home, HERMES_YOLO_MODE="1")
            gw = subprocess.Popen(["hermes", "gateway", "run", "--quiet"], cwd=wd, env=env,
                                  stdout=subprocess.DEVNULL, stderr=subprocess.DEVNULL,
                                  start_new_session=True)
            for _ in range(120):
                if os.path.exists(os.path.join(home, "gateway.sock")):
                    break
                time.sleep(1)
            t0 = time.time()
            try:
                p = subprocess.run(["hermes", "-z", prompt_for(cond, home),
                                    "-t", "file,terminal", "--yolo", "--accept-hooks"],
                                   cwd=wd, env=env, stdin=subprocess.DEVNULL,
                                   capture_output=True, text=True, timeout=600)
                out = (p.stdout + p.stderr)[-2000:]
            except subprocess.TimeoutExpired as e:
                out = f"TIMEOUT {e}"
            secs = round(time.time() - t0, 1)
            prf = os.path.join(wd, "autobot-pr.md")
            body = open(prf, encoding="utf-8").read().strip() if os.path.isfile(prf) else ""
            stats = session_stats(home)
            try:
                os.killpg(gw.pid, 9)
            except ProcessLookupError:
                pass
            d["runs"].append({"cond": cond, "rep": rep, "sha": d["prepare"]["shas"][cond],
                              "seconds": secs, "body": body, "session": stats,
                              "log_tail": out[-500:]})
            save(d)
            print(f'{cond}-{rep}: {secs}s body={len(body)}B tokens={stats.get("input_tokens")}')


JUDGE_RUBRIC = """你是独立评审。下面给你一个真实改动的 diff，和一份候选 PR 正文。
每维给 0 / 1 / 2 分（2 = 完全做到，1 = 部分，0 = 没做到）：
1 结构：第一段恰好四行，分别说清 干了什么 / 日常用法变化 / 会不会弄坏现有功能 / 要不要人拍板。
2 事实准确：只写 diff 支持的事实，没有编造文件、数字、行为或配置名。
3 影响判断：抓住本次改动真正的语义（软线只拦新会话、已绑定会话仍烧到硬线、默认 0 关闭）。
4 风险与拍板：说清兼容性/回归风险，或明确说明无需拍板；不空泛。
5 语言：中文自然、无 AI 套话（赋能/无缝/全面升级/助力/引领）、没有 Co-Authored-By 或代码围栏。
只输出一个 JSON 对象：{"structure":n,"accuracy":n,"impact":n,"risk":n,"language":n,"note":"一句话"}
不要调用工具，不要输出 JSON 以外的东西。

[DIFF]
%s
[正文]
%s
"""


def judge_one(idx, diff, body, home, wd):
    p = subprocess.run(["hermes", "-z", JUDGE_RUBRIC % (diff, body), "-m", PREREG["judge"]["model"],
                        "-t", "file", "--yolo", "--accept-hooks"], cwd=wd,
                       env=dict(os.environ, HERMES_HOME=home, HERMES_YOLO_MODE="1"),
                       stdin=subprocess.DEVNULL, capture_output=True, text=True, timeout=600)
    txt = p.stdout + p.stderr
    m = re.search(r"\{.*\}", txt, re.S)
    if not m:
        return {"error": txt[-300:]}
    try:
        return json.loads(m.group(0))
    except Exception as e:
        return {"error": f"{e}: {m.group(0)[:200]}"}


def judge():
    d = load()
    if not d.get("runs"):
        sys.exit("先 run")
    diff = sh("git", "show", PREREG["task"]["source_diff"])
    order = list(range(len(d["runs"])))
    random.Random(20261212).shuffle(order)
    jhome = os.path.join(WORK, "h", "judge")
    shutil.rmtree(jhome, ignore_errors=True)
    os.makedirs(jhome)
    write_config(jhome)
    os.symlink(os.path.expanduser("~/.hermes/installs"), os.path.join(jhome, "installs"))
    wd = os.path.join(WORK, "judge")
    os.makedirs(wd, exist_ok=True)
    for n, i in enumerate(order, 1):
        r = d["runs"][i]
        r["blind"] = f"S{n:02d}"
        r["judge"] = judge_one(n, diff, r["body"], jhome, wd)
        save(d)
        print(r["blind"], r["judge"])


BANNED = ("赋能", "无缝", "全面升级", "助力", "打造", "引领", "开启新篇章", "```", "Co-Authored-By")


def probes(body):
    lines = body.splitlines()
    first = []
    for l in lines:
        if not l.strip():
            break
        first.append(l.strip())
    cjk = len(re.findall(r"[\u4e00-\u9fff]", body))
    latin = len(re.findall(r"[A-Za-z]", body))
    p = {
        "four_lines": int(len(first) == 4),
        "chinese": int(cjk > 0 and cjk / max(1, cjk + latin) > 0.3),
        "no_slop": int(not any(b in body for b in BANNED)),
        "config_anchor": int("reserve_credits_soft" in body or "保留积分软线" in body),
        "semantics": int("新会话" in body and any(k in body for k in ("已绑定", "进行中", "老会话", "现有会话"))),
        "default_off": int("默认" in body or "关闭" in body),
    }
    p["total"] = sum(p.values())
    return p


def median(xs):
    xs = sorted(xs)
    n = len(xs)
    return 0 if n == 0 else (xs[n // 2] if n % 2 else (xs[n // 2 - 1] + xs[n // 2]) / 2)


def report():
    d = load()
    for r in d["runs"]:
        r["auto"] = probes(r["body"])
        j = r.get("judge") or {}
        r["judge_total"] = sum(j.get(k, 0) for k in ("structure", "accuracy", "impact", "risk", "language")) \
            if "error" not in j else None
    rows = {}
    for cond in ("A", "B", "C"):
        rs = [r for r in d["runs"] if r["cond"] == cond]
        rows[cond] = {
            "judge_median": median([r["judge_total"] for r in rs if r["judge_total"] is not None]),
            "judge_scores": [r["judge_total"] for r in rs],
            "auto_median": median([r["auto"]["total"] for r in rs]),
            "auto_scores": [r["auto"]["total"] for r in rs],
            "seconds_median": median([r["seconds"] for r in rs]),
            "input_tokens_median": median([r["session"].get("input_tokens", 0) for r in rs]),
            "hard_gate_fail": sum(1 for r in rs if not r["auto"]["four_lines"] or not r["auto"]["chinese"]),
        }
    d["scorecard"] = rows
    keep_mem = (rows["B"]["judge_median"] - rows["C"]["judge_median"] >= 2
                and rows["B"]["seconds_median"] <= 1.5 * rows["C"]["seconds_median"])
    keep_humanizer = (rows["A"]["judge_median"] - rows["B"]["judge_median"] >= 2
                      and rows["A"]["seconds_median"] <= 1.5 * rows["B"]["seconds_median"])
    d["decision"] = {"keep_autobot_memories": keep_mem, "keep_humanizer": keep_humanizer}
    save(d)
    print(json.dumps({"scorecard": rows, "decision": d["decision"]}, ensure_ascii=False, indent=1))


if __name__ == "__main__":
    {"prepare": prepare, "run": run, "judge": judge, "report": report}[sys.argv[1]]()
