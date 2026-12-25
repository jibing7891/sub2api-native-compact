"""Offline end-to-end checks with disposable Codex databases and a fake URI handler."""
import json
from pathlib import Path
import runpy
import sqlite3
import tempfile
import unittest
from urllib.parse import parse_qs, urlsplit

W = runpy.run_path(str(Path(__file__).with_name("draft_watch.pyw")))
LIMIT = "当前会话已达 100 轮上限，请新开会话继续【本地代理】历史含附加工具声明，未重发。"


class WatchTest(unittest.TestCase):
    def setUp(self):
        tmp = tempfile.TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        self.home = Path(tmp.name)
        self.path = self.home / "sessions" / "log.jsonl"
        self.path.parent.mkdir()
        self.project = self.home / "任务 & 项目"
        self.project.mkdir()
        db = sqlite3.connect(self.home / "state_5.sqlite")
        db.execute("create table threads(id,cwd,rollout_path,archived,agent_role,attached_thread_parent_id)")
        db.execute("insert into threads values('a',?,?,0,NULL,NULL)", (str(self.project), str(self.path)))
        db.commit()
        db.close()
        self.db = sqlite3.connect(self.home / "logs_2.sqlite")
        self.addCleanup(self.db.close)
        self.db.execute("create table logs(id integer primary key,ts,thread_id,target,feedback_log_body)")
        self.opened = []
        self.w = W["Watch"](self.home, self.opened.append)

    def log(self, when, message=LIMIT):
        self.db.execute("insert into logs(ts,thread_id,target,feedback_log_body) values(?,'a',?,?)",
                        (when, "codex_core::session::turn", message))
        self.db.commit()

    def write(self, stamp, task="修复编译 & 单测", newer=False, attachment=False, message=LIMIT):
        parts = [{"type": "text", "text": task}]
        if attachment:
            parts.append({"type": "image", "url": "private"})
        events = [
            dict(type="task_started", turn_id="t"),
            dict(type="item_completed", turn_id="t", thread_id="a", item=dict(type="UserMessage", content=parts)),
            dict(type="task_complete", turn_id="t", completed_at=stamp, error=dict(message=message)),
        ]
        if newer:
            events.append(dict(type="task_started", turn_id="t2"))
        self.path.write_text("".join(json.dumps({"type": "event_msg", "payload": e}) + "\n" for e in events),
                             encoding="utf-8")

    def test_no_old_popups_delayed_write_and_duplicate(self):
        self.log(90)
        self.write(90)
        self.w.poll(100)
        self.log(101)
        self.w.poll(104)
        self.assertFalse(self.opened)
        self.write(101)
        self.w.poll(106)
        self.log(102)
        self.w.poll(109)
        self.assertEqual(len(self.opened), 1)
        link = urlsplit(self.opened[0])
        self.assertEqual((link.scheme, link.netloc, link.path), ("codex", "threads", "/new"))
        parsed = parse_qs(link.query)
        self.assertEqual(set(parsed), {"path", "prompt"})
        self.assertEqual(parsed["path"], [str(self.project)])
        self.assertTrue(parsed["prompt"][0].startswith("修复编译 & 单测\n\n"))

    def test_other_failure_and_later_turn(self):
        self.w.poll(10)
        self.write(11)
        self.log(11, "quota exhausted")
        self.w.poll(14)
        self.assertFalse(self.opened)
        self.log(16)
        self.write(16, newer=True)
        self.w.poll(20)
        self.w.poll(66)
        self.assertFalse(self.opened)
        self.assertFalse(self.w.pending)

    def test_private_and_attachment(self):
        self.w.poll(10)
        for stamp, task, attachment in [(11,"api_key=example", False), (20, "查附件", True),
                                        (26, "x"*300, False), (31, "访问 https://example.com", False)]:
            self.write(stamp, task, attachment=attachment)
            self.log(stamp)
            self.w.poll(stamp+3)
        self.assertFalse(self.opened)

    def test_launch_failure_does_not_loop(self):
        self.w.poll(10)
        self.write(11)
        self.log(11)
        def fail(link):
            self.opened.append(link)
            raise OSError("not registered")
        self.w.launch = fail
        self.w.poll(14)
        self.w.poll(18)
        self.assertEqual(len(self.opened), 1)
        self.assertEqual(self.w.skipped, 1)

    def test_child_thread_excluded(self):
        conn = sqlite3.connect(self.home / "state_5.sqlite")
        conn.execute("update threads set agent_role='worker'")
        conn.commit()
        conn.close()
        self.w.poll(10)
        self.write(11)
        self.log(11)
        self.w.poll(14)
        self.assertFalse(self.opened)

    def test_bare_directive_and_quoted_message(self):
        direct = "当前会话已达 100 轮上限，请新开会话继续（前面已完成对话不受影响）"
        self.w.poll(70)
        self.log(71, direct)
        self.write(71, message="有人提到了" + direct)
        self.w.poll(74)
        self.assertFalse(self.opened)
        self.write(85, message=direct)
        self.log(85, direct)
        self.w.poll(88)
        self.assertEqual(len(self.opened), 1)

    def test_startup_database_delay(self):
        self.log(80)
        self.write(80)
        self.w.started = 90
        self.log(92)
        self.write(92)
        self.w.poll(96)
        self.assertEqual(len(self.opened), 1)

    def test_codex_json_error_and_wrong_error_code(self):
        self.w.poll(20)
        for stamp, code, expected in [(21, "insufficient_quota", 0),
                                      (29, "invalid_request_error", 1)]:
            msg = json.dumps({"error": {"code": code, "message": LIMIT,
                                        "type": "invalid_request_error"}}, ensure_ascii=False)
            self.log(stamp, msg)
            self.write(stamp, message=msg)
            self.w.poll(stamp + 3)
            self.assertEqual(len(self.opened), expected)


if __name__ == "__main__":
    unittest.main()
