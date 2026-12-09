#!/usr/bin/env python3
"""scripts/autobot.py 的分片预算自检：python3 scripts/autobot_test.py（只用标准库）。

分片预算坏了不会报错，只会静默跳过仓库——所以钉住两件事：预算用尽后不再开新仓，
以及已经产出的报告照常算数（不能因为跳过就判整片失败）。
"""
import argparse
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
    test_shard_lands_its_own_reports()


def test_shard_lands_its_own_reports():
    """片内落地：这一次运行刚分析出来的报告紧接着就被选中开 PR，不用等全量汇总。"""
    d = tempfile.mkdtemp()
    autobot.REPORT_DIR = d
    autobot.REPORT = os.path.join(d, "autobot-report.md")
    autobot.MIN_REPO_SECONDS = 0
    autobot.past_attempts = lambda: {}
    autobot.branch_exists = lambda branch: False
    landed = []

    def fake_analyze(src, lines, pol, hist, left=None):
        with open(autobot.report_path(src), "w", encoding="utf-8") as f:
            f.write("# 报告\n值得度: 3\n适配: 无\n")
        return "报告"

    autobot.analyze = fake_analyze
    autobot.land = lambda src, rp, pol, args, lines: landed.append(src) or 1
    os.environ["SHARD_BUDGET_SECONDS"] = ""
    sys.argv = ["autobot.py", "--phase", "all", "--shard", "0/22", "--land-max", "1"]
    assert autobot.main() == 0, "片内落地不该判整片失败"
    # 分片 0/22 是 4 个仓，land_max 1 只能落一条（片内名额按片算，不是按全量）
    assert len(landed) == 1, f"--land-max 1 应只落 1 条，实际 {landed}"
    assert autobot.land_max_of(argparse.Namespace(land_max=0), {"land_max": 3}) == 3
    print("OK: 片内落地只提 1 条，用的是本轮刚产出的报告；不加参数仍按 AutoBot.yml")


if __name__ == "__main__":
    main()
