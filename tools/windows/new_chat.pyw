"""Read a confirmed turn limit, and offer a local Codex draft."""
from contextlib import closing
from datetime import datetime
from pathlib import Path
from urllib.parse import urlencode, quote
import json
import os
import re
import sqlite3
import time

TITLE = "新对话草稿"
ADVICE = "请先核对工作区和已有进度，保留本地改动，避免重复操作。"
LIMIT = "当前会话已达 100 轮上限"
LOCAL = "【本地代理】"


def local_path(value):
    value = str(value).removeprefix("\\\\?\\")
    path = Path(value)
    if not path.is_absolute() or path.drive.startswith("\\\\"):
        raise ValueError("请选择本机项目目录。")
    return path.resolve()


def read_db(path):
    return closing(sqlite3.connect(path.as_uri() + "?mode=ro", uri=True, timeout=1))


def is_turn_limit(message):
    # Only the terminal error field is eligible. Never scan ordinary chat text.
    if not isinstance(message, str) or LIMIT not in message:
        return False
    message = message.strip()
    wrapper = re.match(r"(?i)^(?:unexpected status )?(?:http[/\d.]*\s+)?400(?: bad request)?\s*:\s*", message)
    if wrapper:
        message = message[wrapper.end():].split(", url:", 1)[0].strip()
    if message.startswith("{"):
        try:
            data, _ = json.JSONDecoder().raw_decode(message)
            error = data.get("error")
            if not isinstance(error, dict) or error.get("code") not in (None, "", "invalid_request_error"):
                return False
            message = error.get("message")
            if not isinstance(message, str):
                return False
        except ValueError:
            return False
    original, marker, hint = message.strip().partition(LOCAL)
    if marker and "未重发" not in hint:
        return False
    directive = LIMIT + "，请新开会话继续"
    return original.strip() in (directive, directive + "（前面已完成对话不受影响）")


def failed_prompt(path, thread, stamp):
    # Read only the tail. Never copy tools, system text or attachments to a draft.
    with path.open("rb") as handle:
        handle.seek(0, 2)
        offset = max(0, handle.tell() - 512 * 1024)
        handle.seek(offset)
        if offset:
            handle.readline()
        turn = None
        text = None
        complete = False
        user_items = 0
        for line in handle:
            if b'"event_msg"' not in line:
                continue
            event = json.loads(line)
            if event.get("type") != "event_msg":
                continue
            data = event.get("payload") or {}
            kind = data.get("type")
            if kind == "task_started":
                turn = data.get("turn_id")
                text = None
                complete = False
                user_items = 0
            elif turn and data.get("turn_id") == turn:
                item = data.get("item") or {}
                if kind == "item_completed" and item.get("type") == "UserMessage":
                    user_items += 1
                    parts = item.get("content", [])
                    text = None
                    if (data.get("thread_id") == thread and len(parts) == 1
                            and parts[0].get("type") == "text" and not parts[0].get("text_elements")):
                        text = (parts[0].get("text") or "").strip()
                elif kind == "task_complete":
                    message = (data.get("error") or {}).get("message") or ""
                    complete = (abs((data.get("completed_at") or 0) - stamp) <= 2
                                and is_turn_limit(message))
                elif kind == "turn_aborted":
                    complete = False
    if complete and user_items == 1 and text and len(text) <= 1200:
        return text, turn
    return None


def latest(home):
    with read_db(home / "logs_2.sqlite") as logs:
        row = logs.execute("""
            SELECT thread_id,ts FROM logs
            WHERE ts >= ? AND target='codex_core::session::turn'
              AND thread_id IS NOT NULL AND feedback_log_body LIKE ?
            ORDER BY ts DESC,ts_nanos DESC LIMIT 1
        """, (int(time.time()) - 7 * 86400, "%" + LIMIT + "%")).fetchone()
    if not row:
        return None
    return for_failure(home, *row)


def for_failure(home, thread, stamp, *, automatic=False):
    with read_db(home / "state_5.sqlite") as state:
        sql = "SELECT rollout_path,cwd FROM threads WHERE id=? AND archived=0"
        if automatic:
            sql += " AND agent_role IS NULL AND attached_thread_parent_id IS NULL"
        row = state.execute(sql, (thread,)).fetchone()
    if not row:
        return None
    path, project = map(local_path, row)
    if (not path.is_relative_to(local_path(home / "sessions")) or path.suffix != ".jsonl"
            or not project.is_dir()):
        return None
    prompt = failed_prompt(path, thread, stamp)
    if not prompt:
        return None
    text, turn = prompt
    return (project, text, stamp, turn) if automatic else (project, text, stamp)


def new_chat(project, prompt):
    if not project.is_dir() or not prompt.strip():
        raise ValueError("请核对项目目录并填写任务。")
    url = "codex://threads/new?" + urlencode(
        {"path": str(project), "prompt": prompt.strip()}, quote_via=quote)
    if len(url) > 1900:
        raise ValueError("草稿太长，请精简文字或复制后在 Codex 里粘贴。")
    return url


def main():
    import tkinter as tk
    from tkinter import ttk, messagebox
    root = tk.Tk()
    root.withdraw()
    root.title(TITLE)
    try:
        match = latest(Path.home() / ".codex")
    except (ValueError, OSError, sqlite3.Error, TypeError, AttributeError):
        match = None
    if not match:
        messagebox.showinfo(TITLE, "找不到可安全提取的最近触限任务。请在原项目按 Ctrl+N，填写任务和进度。", parent=root)
        root.destroy()
        return
    project, task, stamp = match
    frame = ttk.Frame(root, padding=22)
    frame.pack(fill="both", expand=True)
    ttk.Label(frame, text="在同一项目新建对话", font=("Microsoft YaHei UI", 15, "bold")).pack(anchor="w")
    ttk.Label(frame, text=f"{project}    {datetime.fromtimestamp(stamp):%m-%d %H:%M:%S}",
              wraplength=580).pack(anchor="w", pady=(5, 16))
    ttk.Label(frame, text="检查任务，按需补充进度。请移除密钥和私人信息。").pack(anchor="w")
    editor = tk.Text(frame, width=58, height=9, font=("Microsoft YaHei UI", 11), wrap="word",
                     padx=12, pady=12, undo=True)
    editor.pack(fill="both", expand=True, pady=10)
    editor.insert("1.0", task + "\n\n" + ADVICE)
    ttk.Label(frame, text="只预填新对话，原聊天保留。点击 Codex 中的发送按钮后才会提交。").pack(anchor="w")
    actions = ttk.Frame(frame)
    actions.pack(fill="x", pady=(18, 0))

    def open_chat():
        try:
            link = new_chat(project, editor.get("1.0", "end-1c"))
            os.startfile(link)
        except ValueError as exc:
            messagebox.showwarning(TITLE, str(exc), parent=root)
        except OSError:
            messagebox.showwarning(TITLE, "无法打开 Codex。请复制任务，在同一项目按 Ctrl+N。", parent=root)
        else:
            root.destroy()

    ttk.Button(actions, text="打开 Codex 新对话", command=open_chat).pack(side="right")
    ttk.Button(actions, text="取消", command=root.destroy).pack(side="right", padx=10)
    root.deiconify()
    root.mainloop()


if __name__ == "__main__":
    main()
