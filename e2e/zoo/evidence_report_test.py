"""Self-test of evidence_report.py: python3 e2e/zoo/evidence_report_test.py (no model, no cluster)."""
import json
import os
import sys
import tempfile
import unittest

sys.path.insert(0, os.path.dirname(os.path.abspath(__file__)))
import evidence_report as er  # noqa: E402


def write(root, rel, run):
    p = os.path.join(root, rel)
    os.makedirs(os.path.dirname(p), exist_ok=True)
    with open(p, "w") as f:
        json.dump(run, f)


class ReportTest(unittest.TestCase):
    def test_collect_and_summarize(self):
        with tempfile.TemporaryDirectory() as root:
            run = {"context_docs": [{"name": "alert", "chars": 10}, {"name": "k8s_state", "chars": 99, "truncated": True}],
                   "cited_docs": ["k8s_state", "ghost"], "diagnosis": {"conclusion": {"category": "oom"}}}
            write(root, "t/a1/c001/s1/state/ai-runs/a.json", run)
            write(root, "t/a1/c001/s1/state/ai-runs/old.json", {"diagnosis": {}})  # no trace: skipped, counted
            write(root, "t/a1/c001/s1/state/other/b.json", run)  # not an ai-runs dir
            scen, untraced = er.collect([root], "")
            self.assertEqual(list(scen), ["s1"])
            self.assertEqual(untraced, 1)
            d = scen["s1"][0]
            self.assertEqual(d["conclusion"], "oom")
            self.assertEqual(er.summarize(scen["s1"]), (["alert"], ["ghost"]))


if __name__ == "__main__":
    unittest.main()
