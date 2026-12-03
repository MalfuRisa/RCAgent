"""Exercise the cross-process delivery fence without a real model call."""

import tempfile
import unittest

from workspace.incident_turns import TurnRepository


class IncidentTurnTests(unittest.IsolatedAsyncioTestCase):
    async def test_expired_turn_cannot_overwrite_new_delivery(self):
        with tempfile.TemporaryDirectory() as root:
            first_process = TurnRepository(root, owner="owner")
            second_process = TurnRepository(root, owner="owner")
            first_input = {"incident_text": "故障首问", "message_id": "first"}
            first = await first_process.admit(first_input)
            self.assertEqual(first.status, "admitted")
            duplicate = await second_process.admit(first_input)
            self.assertEqual((duplicate.status, duplicate.run_id), ("running", first.run_id))
            with self.assertRaisesRegex(ValueError, "另一条输入"):
                await second_process.admit({**first_input, "incident_text": "不同输入"})

            await second_process.repository.transact(lambda db: db.execute(
                "UPDATE incident_turns SET lease_until=0 WHERE run_id=?", (first.run_id,)))
            retry = await second_process.admit(first_input)
            self.assertEqual(retry.status, "interrupted")
            second_input = {"incident_id": first.incident_id, "incident_text": "新问题", "message_id": "second"}
            second = await second_process.admit(second_input)
            self.assertEqual(second.seq, 2)
            self.assertTrue(await second_process.deliver(second, {"body": "新答复"}, {"body": "新答复"}, None))
            self.assertFalse(await first_process.heartbeat(first))
            self.assertFalse(await first_process.deliver(first, {"body": "迟到答复"}, {}, None))
            saved = await first_process.admit(second_input)
            self.assertEqual(saved.result, {"body": "新答复"})
