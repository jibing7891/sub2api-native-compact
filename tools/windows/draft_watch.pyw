"""Prepare a new Codex draft after a confirmed local turn limit. No send action."""
import argparse
import json
import os
from pathlib import Path
import re
import runpy
import sqlite3
import subprocess
import time

CHAT = runpy.run_path(str(Path(__file__).with_name("new_chat.pyw")))
HOME = Path.home() / ".codex"
RUNTIME = Path(os.environ.get("LOCALAPPDATA", Path.home())) / "Sub2CompactDraft"
WAIT_SECONDS = 2
EXPIRY = 45
READ_ERRORS = (sqlite3.Error, OSError, TypeError, ValueError, AttributeError, KeyError, IndexError)
# Do not put credentials, special directives or pasted private material into
# an automatically launched URI. Longer/complex tasks stay in the manual preview.
REVIEW = re.compile(
    r"(?i)(?:\b(?:bearer|basic|authorization|password|secret|cookie|token|api[-_ ]?key)\b"
    r"|密钥|口令|密码|私钥|令牌|验证码|sk[-_]|gh[pousr]_|github_pat_|[a-z0-9_+=/-]{28,}"
    r"|https?://|://|@|\d{9}|[\x00-\x1f\x7f]|[<>\x60]|^\s*[/!]|(?:^|\s)[A-Z]:\\)"
)


def progress(project):
    # Use only a short, public revision label. No status filters, hooks,
    # external diff helpers, remote operations, or filenames.
    git = Path(os.environ.get("ProgramFiles", r"C:\Program Files")) / "Git" / "cmd" / "git.exe"
    if not git.is_file() or not (project / ".git").exists():
        return ""
    try:
        result = subprocess.run(
            [str(git), "--no-optional-locks", "--no-pager", "--no-lazy-fetch",
             "-c", "core.fsmonitor=false", "-C", str(project), "rev-parse", "--short=9", "HEAD"],
            capture_output=True, stdin=subprocess.DEVNULL, timeout=3,
            creationflags=getattr(subprocess, "CREATE_NO_WINDOW", 0))
        revision = result.stdout.strip()
        if result.returncode == 0 and re.fullmatch(rb"[a-f0-9]{9,40}", revision):
            return "当前本地提交为 " + revision.decode("ascii") + "。"
    except (OSError, subprocess.TimeoutExpired):
        pass
    return ""


def make_draft(match):
    project, text, stamp = match
    if REVIEW.search(text) or len(text) > 500:
        return None
    when = time.strftime("%m-%d %H:%M", time.localtime(stamp))
    context = f"上一段对话于 {when} 达到上限。" + progress(project) + CHAT["ADVICE"]
    try:
        return CHAT["new_chat"](project, text + "\n\n" + context)
    except ValueError:
        return None


def read_limits(home, after, now, started):
    with CHAT["read_db"](home / "logs_2.sqlite") as db:
        db.execute("BEGIN")
        latest = db.execute("SELECT COALESCE(MAX(id),0) FROM logs").fetchone()[0]
        if after == latest:
            return latest, []
        if after is None or latest < after:
            after = 0
        rows = db.execute("""
            SELECT thread_id,ts FROM logs WHERE id>? AND id<=? AND ts BETWEEN ? AND ?
              AND target='codex_core::session::turn' AND thread_id IS NOT NULL
              AND feedback_log_body LIKE ? ORDER BY id
            """, (after, latest, max(started, now - EXPIRY), now + 2,
                  "%" + CHAT["LIMIT"] + "%")).fetchall()
    return latest, rows


class Watch:
    def __init__(self, home, launch):
        self.home, self.launch = home, launch
        self.cursor = None
        self.started = None
        self.pending = {}
        self.handled = {}
        self.opened = self.skipped = 0
        self.state = "starting"

    def poll(self, now):
        if self.started is None:
            self.started = now
        self.cursor, rows = read_limits(self.home, self.cursor, now, self.started)
        self.handled = {k: v for k, v in self.handled.items() if v > now}
        for thread, stamp in rows:
            self.pending[thread] = max(stamp, self.pending.get(thread, 0))
        self.state = "watching"
        for thread, stamp in list(self.pending.items()):
            if now - stamp < WAIT_SECONDS:
                continue
            if now - stamp > EXPIRY:
                self.skipped += 1
                del self.pending[thread]
                continue
            try:
                match = CHAT["for_failure"](self.home, thread, stamp, automatic=True)
            except READ_ERRORS:
                match = None
            if not match:  # The app may still be flushing the last event.
                continue
            del self.pending[thread]
            key = (thread, match[3])
            if key in self.handled:
                continue
            self.handled[key] = now + EXPIRY + WAIT_SECONDS
            try:
                link = make_draft(match[:3])
                if link:
                    if CHAT["for_failure"](self.home, thread, stamp, automatic=True) != match:
                        self.skipped += 1
                        continue
                    self.launch(link)
                    self.opened += 1
                    self.state = "draft_opened"
                    continue
            except READ_ERRORS:
                pass
            self.skipped += 1
            self.state = "manual_review"


def status_file():
    return RUNTIME / "status.json"


def write_status(watcher):
    # No chat text, paths, credentials, session IDs or URLs are persisted here.
    temp = RUNTIME / "status.tmp"
    temp.write_text(json.dumps(dict(state=watcher.state, opened=watcher.opened,
                                    skipped=watcher.skipped, pid=os.getpid(), at=int(time.time()))),
                    encoding="utf-8")
    os.replace(temp, status_file())


def acquire(lock):
    import msvcrt
    lock.seek(0)
    try:
        msvcrt.locking(lock.fileno(), msvcrt.LK_NBLCK, 1)
        return True
    except OSError:
        return False


def main():
    parser = argparse.ArgumentParser()
    group = parser.add_mutually_exclusive_group()
    group.add_argument("--stop", action="store_true")
    group.add_argument("--status", action="store_true")
    args = parser.parse_args()
    RUNTIME.mkdir(parents=True, exist_ok=True)
    if args.status:
        try:
            data = json.loads(status_file().read_text(encoding="utf-8"))
            if data["at"] < time.time() - 30:
                data["state"] = "offline"
        except READ_ERRORS:
            data = {"state": "offline"}
        print(json.dumps(data))
        return
    stop = RUNTIME / "stop"
    # A Windows byte-range lock is automatically released on process exit.
    with (RUNTIME / "watch.lock").open("a+b") as lock:
        if args.stop:
            stop.touch()
            end = time.monotonic() + 10
            while not acquire(lock):
                if time.monotonic() >= end:
                    raise SystemExit("停止超时，请查看状态。")
                time.sleep(.1)
            return
        if not acquire(lock):
            return
        stop.unlink(missing_ok=True)
        def launch(link):
            if stop.exists():
                raise InterruptedError()
            os.startfile(link)
        watcher = Watch(HOME, launch)
        previous = None
        last = 0
        try:
            while not stop.exists():
                now = int(time.time())
                try:
                    watcher.poll(now)
                except READ_ERRORS:
                    watcher.state = "waiting_for_codex"
                new = (watcher.state, watcher.opened, watcher.skipped)
                if new != previous or now - last >= 10:
                    try:
                        write_status(watcher)
                    except OSError:
                        time.sleep(WAIT_SECONDS)
                        continue
                    previous, last = new, now
                time.sleep(WAIT_SECONDS)
        finally:
            watcher.state = "stopped"
            write_status(watcher)


if __name__ == "__main__":
    main()
