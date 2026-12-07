#!/usr/bin/env python3
"""scripts/autobot.py 的分片预算自检：python3 scripts/autobot_test.py（只用标准库）。

分片预算坏了不会报错，只会静默跳过仓库——所以钉住两件事：预算用尽后不再开新仓，
以及已经产出的报告照常算数（不能因为跳过就判整片失败）。
"""
import os
import sys
import tempfile
import time

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import autobot  # noqa: E402


def main():
    autobot.REPORT = os.path.join(tempfile.mkdtemp(), "autobot-report.md")
    autobot.MIN_REPO_SECONDS = 2
    autobot.past_attempts = lambda: {}
    ran = []

    def fake_analyze(src, lines, pol, hist, left=None):
        time.sleep(1.2)
        ran.append(src)
        return "报告"

    autobot.analyze = fake_analyze
    os.environ["SHARD_BUDGET_SECONDS"] = "4"
    # 分片 0/22 = 4 个仓库：4 秒预算下跑得完的第一个、第二个，剩下两个必须被跳过
    sys.argv = ["autobot.py", "--phase", "analyze", "--shard", "0/22"]
    code = autobot.main()
    report = open(autobot.REPORT, encoding="utf-8").read()

    assert code == 0, f"跳过仓库不该判整片失败，实际退出码 {code}"
    assert len(ran) == 2, f"4 秒预算应只开 2 个仓，实际开了 {len(ran)} 个"
    assert "时间预算用尽" in report, "跳过没写进报告，人审时看不到"
    print("OK: 预算用尽后停止开仓，已有报告照常交付")


if __name__ == "__main__":
    main()
