"""Synthetic fixtures for the local preview. Nothing launches or calls an API."""
from pathlib import Path
from tempfile import TemporaryDirectory
from urllib.parse import parse_qs, urlsplit
from unittest.mock import patch
import json
import runpy
import sqlite3
import time
import unittest

CHAT = runpy.run_path(str(Path(__file__).with_name("new_chat.pyw")))
ERROR = "当前会话已达 100 轮上限，请新开会话继续【本地代理】历史含附加工具声明，未重发。"


class DraftTest(unittest.TestCase):
    def setUp(self):
        tmp = TemporaryDirectory()
        self.addCleanup(tmp.cleanup)
        home = self.home = Path(tmp.name) / ".codex"
        home.mkdir()
        self.project = home / "本地项目 & 测试"
        self.project.mkdir()
        path = self.path = home / "sessions" / "2026" / "demo.jsonl"
        path.parent.mkdir(parents=True)
        self.stamp = int(time.time()) - 1
        logs = sqlite3.connect(home / "logs_2.sqlite")
        logs.execute("create table logs(thread_id,ts,ts_nanos,target,feedback_log_body)")
        logs.execute("insert into logs values(?,?,?,?,?)",
                     ("local", self.stamp, 0, "codex_core::session::turn", ERROR))
        logs.commit()
        logs.close()
        state = sqlite3.connect(home / "state_5.sqlite")
        state.execute("create table threads(id,rollout_path,cwd,archived)")
        state.execute("insert into threads values(?,?,?,0)", ("local", str(path), str(self.project)))
        state.commit()
        state.close()
        self.parts = [{"type": "text", "text": "继续任务 #1 & ?新=2", "text_elements": []}]

    def write(self, *, shift=0, thread="local", message=ERROR, newer=False):
        items = [
            {"type": "task_started", "turn_id": "turn"},
            {"type": "item_completed", "thread_id": thread, "turn_id": "turn",
             "item": {"type": "UserMessage", "content": self.parts}},
            {"type": "item_completed", "thread_id": thread, "turn_id": "turn",
             "item": {"type": "AgentMessage", "content": [{"type": "text", "text": "private"}]}},
            {"type": "task_complete", "completed_at": self.stamp + shift,
             "turn_id": "turn", "error": {"message": message}},
        ]
        if newer:
            items.append({"type": "task_started", "turn_id": "new"})
        with self.path.open("w", encoding="utf-8") as handle:
            for item in items:
                handle.write(json.dumps({"type": "event_msg", "payload": item}) + "\n")

    def test_draft(self):
        self.write()
        project, task, stamp = CHAT["latest"](self.home)
        self.assertEqual((project, task, stamp), (self.project, self.parts[0]["text"], self.stamp))
        uri = urlsplit(CHAT["new_chat"](project, task))
        self.assertEqual((uri.scheme, uri.netloc, uri.path), ("codex", "threads", "/new"))
        self.assertEqual(parse_qs(uri.query), {"path": [str(project)], "prompt": [task]})

    def test_mismatches(self):
        for kwargs in (dict(shift=120), dict(thread="other"), dict(message="other error"), dict(newer=True)):
            with self.subTest(**kwargs):
                self.write(**kwargs)
                self.assertIsNone(CHAT["latest"](self.home))

    def test_attachment(self):
        self.parts.append({"type": "image", "url": "not-copied"})
        self.write()
        self.assertIsNone(CHAT["latest"](self.home))

    def test_oversize_and_empty_draft(self):
        for value in (" ", "中" * 500):
            with self.assertRaises(ValueError):
                CHAT["new_chat"](self.project, value)

    def test_cancel_and_preview(self):
        import tkinter as tk
        from tkinter import ttk

        self.write()
        def run_ui(root):
            frame = root.winfo_children()[0]
            actions = frame.winfo_children()[-1]
            editor = next(node for node in frame.winfo_children() if isinstance(node, tk.Text))
            self.assertEqual(editor.get("1.0", "end-1c"), self.parts[0]["text"] + "\n\n" + CHAT["ADVICE"])
            editor.delete("1.0", "end")
            editor.insert("1.0", "edited draft")
            buttons = [b for b in actions.winfo_children() if isinstance(b, ttk.Button)]
            next(b for b in buttons if b.cget("text") == action).invoke()

        with patch.object(Path, "home", return_value=self.home.parent), \
                patch("tkinter.messagebox.showinfo", side_effect=AssertionError("no draft")), \
                patch("tkinter.messagebox.showwarning", side_effect=AssertionError("invalid draft")), \
                patch.object(tk.Tk, "mainloop", run_ui), patch.object(tk.Tk, "deiconify"), \
                patch("os.startfile", create=True) as launch:
            action = "取消"
            CHAT["main"]()
            launch.assert_not_called()
            action = "打开 Codex 新对话"
            CHAT["main"]()
            launch.assert_called_once_with(CHAT["new_chat"](self.project, "edited draft"))


if __name__ == "__main__":
    unittest.main()
