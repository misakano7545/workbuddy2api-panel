#!/usr/bin/env python3
"""面向智能体的文本盘点：字节数 / 是否入库 / 章节标题。

用法：python3 scripts/agent-context/measure.py [--json]
只读，不改仓库；输出给 AUDIT.md 与消融实验引用。
"""
import json
import os
import re
import subprocess
import sys

ROOT = os.path.dirname(os.path.dirname(os.path.dirname(os.path.abspath(__file__))))
TARGETS = [
    "AGENTS.md",
    ".github/autobot-memories/USER.md",
    ".github/autobot-memories/MEMORY.md",
    ".github/autobot-skills/humanizer/SKILL.md",
    "internal/ratelimit/README.md",
    "README.md",
    "AutoBot.yml",
    "scripts/autobot.py",
    ".github/workflows/autobot.yml",
]


def tracked(path):
    r = subprocess.run(["git", "ls-files", "--error-unmatch", path],
                       cwd=ROOT, capture_output=True, text=True)
    return r.returncode == 0


def headings(text):
    return [m.group(2).strip() for m in re.finditer(r"^(#{1,4})\s+(.+)$", text, re.M)]


def stat(path):
    full = os.path.join(ROOT, path)
    if not os.path.isfile(full):
        return None
    text = open(full, encoding="utf-8", errors="replace").read()
    return {
        "path": path,
        "bytes": len(text.encode()),
        "tracked": tracked(path),
        "lines": text.count("\n") + 1,
        "headings": headings(text),
        # 中文段落数只做规模参考；真实分类在 AUDIT.md
        "paragraphs": len([p for p in re.split(r"\n\s*\n|\n§\n", text) if p.strip()]),
    }


def main():
    rows = [r for r in (stat(p) for p in TARGETS) if r]
    docs = []
    for base, _, files in os.walk(os.path.join(ROOT, "docs")):
        for f in files:
            if f.endswith(".md"):
                p = os.path.relpath(os.path.join(base, f), ROOT)
                docs.append({"path": p, "bytes": os.path.getsize(os.path.join(base, f)), "tracked": False})
    total = sum(r["bytes"] for r in rows)
    out = {"files": rows, "docs_dir": {"count": len(docs), "bytes": sum(d["bytes"] for d in docs),
                                       "tracked": 0, "note": "docs/ 被 .gitignore 忽略，只在本地磁盘"},
           "total_bytes": total}
    if "--json" in sys.argv:
        print(json.dumps(out, ensure_ascii=False, indent=1))
        return
    for r in rows:
        print(f'{r["bytes"]:>7}  {"tracked" if r["tracked"] else "untracked":9}  {r["path"]}')


if __name__ == "__main__":
    main()
