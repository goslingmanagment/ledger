import copy
import importlib.util
import unittest
from pathlib import Path
from unittest.mock import patch

spec = importlib.util.spec_from_file_location("receipts", Path(__file__).with_name("brief-receipts.py"))
receipts = importlib.util.module_from_spec(spec)
spec.loader.exec_module(receipts)


class BriefReceipts(unittest.TestCase):
    def setUp(self):
        dm = dict(channel="telegram", accountId="chat", to="telegram:123")
        self.job = dict(id="nightly", declarationKey=receipts.DECLARATION, delivery=dict(dm, mode="announce"))
        self.entry = dict(jobId="nightly", action="finished", status="ok", delivered=True, deliveryStatus="delivered",
                          summary="**💰 Байбит · бриф #7**\nТекст",
                          delivery=dict(resolved=dict(dm, ok=True), receipts=[dict(dm, messageId="42")]))

    def test_only_one_mark_for_the_same_delivered_brief(self):
        second = dict(self.entry, summary="Бриф #7: итог")
        self.assertEqual(receipts.delivered_brief(second, "123"), "7")
        self.entry["delivery"]["receipts"].append(dict(self.entry["delivery"]["receipts"][0], to=123, messageId=43))
        wrong_job = dict(self.entry, jobId="other", summary="Бриф #1")
        responses = [{"jobs": [self.job]}, {"entries": [wrong_job, self.entry, second]}]
        with patch.object(receipts, "openclaw", side_effect=responses), \
                patch.object(receipts.subprocess, "run") as mark:
            receipts.main()
            mark.assert_called_once_with([receipts.LEDGER, "brief-sent", "--brief", "7"],
                                         check=True, stdout=receipts.subprocess.DEVNULL)

    def test_incomplete_or_conflicting_delivery(self):
        for field in ("resolved", "receipts"):
            for change in (dict(channel="other"), dict(accountId="other"), dict(to="124")):
                with self.subTest(field=field, change=change):
                    entry = copy.deepcopy(self.entry)
                    part = entry["delivery"][field]
                    (part if field == "resolved" else part[0]).update(change)
                    self.assertIsNone(receipts.delivered_brief(entry, "123"))
        valid = self.entry["delivery"]["receipts"][0]
        for parts in (None, [], [None], [valid, dict(valid, to="124")], [dict(valid, messageId=0)],
                      [dict(valid, ok=False)], [dict(valid, error="rejected")],
                      [dict(valid, messageId="")], [dict(valid, messageId=None)]):
            entry = dict(self.entry, delivery=dict(self.entry["delivery"], receipts=parts))
            self.assertIsNone(receipts.delivered_brief(entry, "123"))
        for change in (dict(delivered=False), dict(action="started"), dict(status="error"),
                       dict(deliveryStatus="pending"), dict(summary="Бриф #7 не доставлен"), dict(summary="")):
            self.assertIsNone(receipts.delivered_brief(dict(self.entry, **change), "123"))

    def test_only_an_unambiguous_private_job(self):
        for jobs in ([], [self.job, self.job], [dict(self.job, declarationKey="other")],
                     [dict(self.job, delivery=dict(self.job["delivery"], to="-123"))]):
            with patch.object(receipts, "openclaw", side_effect=[{"jobs": jobs}]), \
                    patch.object(receipts.subprocess, "run") as mark:
                receipts.main()
                mark.assert_not_called()
