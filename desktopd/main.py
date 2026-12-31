#!/usr/bin/env python3
"""Locus desktopd worker: optional cross-platform desktop NDJSON stdio server.

Supports:
- Linux (X11): virtual mode (Xvfb + openbox) or attach mode (DISPLAY), xdotool + mss/scrot/import.
- macOS (darwin): native display attach, mss/screencapture, Quartz/cliclick/osascript input.
- Windows (win32): native display attach, mss/PowerShell System.Drawing capture, Win32 ctypes input.

Invariants enforced:
- stdout carries ONLY NDJSON responses (warnings/logs are redirected to stderr).
- Zero secrets are echoed or logged (inject_secret never logs or returns its value).
- Frames are captured strictly on explicit `frame` / `screenshot` ops (0 FPS when idle).
- All screen-capturing responses carry `"untrusted": true`.
"""

import base64
from collections import OrderedDict
import io
import json
import os
import shutil
import signal
import subprocess
import sys
import tempfile
import time
import uuid
import warnings

MAX_RETAINED_STATES = 16
STATE_TTL_SECONDS = 120.0


def _showwarning(message, category, filename, lineno, file=None, line=None):
    try:
        sys.stderr.write(warnings.formatwarning(message, category, filename, lineno, line))
        sys.stderr.flush()
    except Exception:
        pass


warnings.showwarning = _showwarning

PLATFORM = sys.platform  # "linux", "darwin", "win32"

LINUX_ALLOWED_APPS = frozenset({
    "xterm",
    "x-terminal-emulator",
    "firefox",
    "chromium",
    "code",
    "gedit",
    "mousepad",
    "pcmanfm",
    "thunar",
    "libreoffice",
    "xclock",
    "xeyes",
})

DARWIN_ALLOWED_APPS = frozenset({
    "Terminal",
    "Safari",
    "Google Chrome",
    "Firefox",
    "Visual Studio Code",
    "TextEdit",
    "Finder",
    "Calculator",
})

WIN32_ALLOWED_APPS = frozenset({
    "notepad",
    "calc",
    "cmd",
    "wt",
    "code",
    "mspaint",
    "explorer",
})


def _stripped_env(display=""):
    if PLATFORM == "win32":
        sysroot = os.environ.get("SystemRoot") or os.environ.get("WINDIR") or r"C:\Windows"
        env = {
            "SYSTEMROOT": sysroot,
            "WINDIR": sysroot,
            "COMSPEC": os.path.join(sysroot, "System32", "cmd.exe"),
            "PATHEXT": ".COM;.EXE;.BAT;.CMD",
            "PATH": os.path.join(sysroot, "System32") + ";" + sysroot,
            "TEMP": os.environ.get("TEMP") or tempfile.gettempdir(),
            "TMP": os.environ.get("TMP") or tempfile.gettempdir(),
        }
        profile = os.environ.get("USERPROFILE")
        if profile:
            env["USERPROFILE"] = profile
        return env
    if PLATFORM == "darwin":
        home = os.environ.get("HOME") or "/tmp"
        return {
            "PATH": "/opt/homebrew/bin:/usr/local/bin:/usr/bin:/bin",
            "HOME": home,
            "TMPDIR": "/tmp",
            "LANG": "C.UTF-8",
        }
    home = os.environ.get("HOME") or "/tmp"
    env = {
        "PATH": "/usr/local/bin:/usr/bin:/bin",
        "HOME": home,
        "TMPDIR": "/tmp",
        "LANG": "C.UTF-8",
    }
    if display:
        env["DISPLAY"] = display
    return env


def _to_pixel(val, max_dim):
    f = float(val)
    if 0.0 <= f <= 1.0:
        return max(0, min(max_dim - 1, int(round(f * max_dim))))
    return max(0, min(max_dim - 1, int(round(f))))


# --- Windows ctypes input helpers (stdlib only, zero extra dependencies) ---

_WIN32_VK = {
    "ctrl": 0x11, "control": 0x11, "control_l": 0x11,
    "alt": 0x12, "alt_l": 0x12,
    "shift": 0x10, "shift_l": 0x10,
    "win": 0x5B, "super": 0x5B, "meta": 0x5B, "cmd": 0x5B,
    "return": 0x0D, "enter": 0x0D,
    "tab": 0x09,
    "escape": 0x1B, "esc": 0x1B,
    "backspace": 0x08,
    "delete": 0x2E, "del": 0x2E,
    "space": 0x20,
    "up": 0x26, "down": 0x28, "left": 0x25, "right": 0x27,
    "home": 0x24, "end": 0x23,
    "pageup": 0x21, "prior": 0x21,
    "pagedown": 0x22, "next": 0x22,
}
for _i in range(1, 13):
    _WIN32_VK[f"f{_i}"] = 0x6F + _i


def _win32_send_unicode_text(text):
    import ctypes
    from ctypes import wintypes

    INPUT_KEYBOARD = 1
    KEYEVENTF_UNICODE = 0x0004
    KEYEVENTF_KEYUP = 0x0002

    class KEYBDINPUT(ctypes.Structure):
        _fields_ = [
            ("wVk", wintypes.WORD),
            ("wScan", wintypes.WORD),
            ("dwFlags", wintypes.DWORD),
            ("time", wintypes.DWORD),
            ("dwExtraInfo", ctypes.POINTER(ctypes.c_ulong)),
        ]

    class _INPUT_UNION(ctypes.Union):
        _fields_ = [("ki", KEYBDINPUT)]

    class INPUT(ctypes.Structure):
        _fields_ = [("type", wintypes.DWORD), ("u", _INPUT_UNION)]

    user32 = ctypes.windll.user32
    events = []
    for ch in text:
        code = ord(ch)
        events.append(INPUT(type=INPUT_KEYBOARD, u=_INPUT_UNION(ki=KEYBDINPUT(0, code, KEYEVENTF_UNICODE, 0, None))))
        events.append(INPUT(type=INPUT_KEYBOARD, u=_INPUT_UNION(ki=KEYBDINPUT(0, code, KEYEVENTF_UNICODE | KEYEVENTF_KEYUP, 0, None))))
    if events:
        arr = (INPUT * len(events))(*events)
        user32.SendInput(len(events), arr, ctypes.sizeof(INPUT))


def _win32_send_key_combo(combo):
    import ctypes

    KEYEVENTF_KEYUP = 0x0002
    user32 = ctypes.windll.user32
    parts = [p.strip().lower() for p in combo.split("+") if p.strip()]
    vks = []
    for p in parts:
        if p in _WIN32_VK:
            vks.append(_WIN32_VK[p])
        elif len(p) == 1 and p.isascii() and (p.isalnum()):
            vks.append(ord(p.upper()))
        else:
            raise ValueError(f"unsupported Windows key token {p!r}")
    for vk in vks:
        user32.keybd_event(vk, 0, 0, 0)
    for vk in reversed(vks):
        user32.keybd_event(vk, 0, KEYEVENTF_KEYUP, 0)


# --- macOS keycode helpers ---

_DARWIN_KEYCODES = {
    "return": 36, "enter": 36, "tab": 48, "space": 49,
    "backspace": 51, "delete": 51, "escape": 53, "esc": 53,
    "left": 123, "right": 124, "down": 125, "up": 126,
}


class DesktopWorker:
    def __init__(self):
        self._mode = "virtual" if PLATFORM == "linux" else "native"
        self._display = ""
        self._width = 1280
        self._height = 720
        self._xvfb = None
        self._openbox = None
        self._states = OrderedDict()

    def _prune_states(self, now=None):
        if now is None:
            now = time.monotonic()
        expired = [sid for sid, entry in self._states.items() if now > entry["expires_at"]]
        for sid in expired:
            del self._states[sid]
        while len(self._states) > MAX_RETAINED_STATES:
            self._states.popitem(last=False)

    def _record_state(self, width, height):
        now = time.monotonic()
        state_id = f"s-{uuid.uuid4().hex[:12]}"
        self._states[state_id] = {
            "display": self._display,
            "width": int(width),
            "height": int(height),
            "created_at": now,
            "expires_at": now + STATE_TTL_SECONDS,
        }
        self._prune_states(now)
        geom = {
            "display": self._display,
            "width": int(width),
            "height": int(height),
            "origin_x": 0,
            "origin_y": 0,
            "scale": 1.0,
        }
        return state_id, geom

    def _validate_state(self, state_id):
        if not state_id:
            return True, "", ""
        self._prune_states()
        entry = self._states.get(state_id)
        if entry is None:
            return False, "stale_state", f"state_id {state_id!r} is unknown or expired; capture a fresh screenshot"
        if (entry["display"], entry["width"], entry["height"]) != (self._display, int(self._width), int(self._height)):
            return False, "stale_state", "display or resolution changed since observation; capture a fresh screenshot"
        return True, "", ""

    def _env(self):
        return _stripped_env(self._display)

    def _require_display(self):
        if not self._display:
            raise RuntimeError("desktop not started; call start first")

    def _run_xdotool(self, args):
        self._require_display()
        xdotool = shutil.which("xdotool")
        if not xdotool:
            raise RuntimeError("xdotool is not installed")
        proc = subprocess.run(
            [xdotool] + args,
            env=self._env(),
            stdout=subprocess.DEVNULL,
            stderr=subprocess.PIPE,
            text=True,
            timeout=10,
        )
        if proc.returncode != 0:
            err = (proc.stderr or "").strip() or f"xdotool exited {proc.returncode}"
            raise RuntimeError(err)

    def _probe_native_resolution(self, fallback_w, fallback_h):
        try:
            import mss

            with mss.mss() as sct:
                mon = sct.monitors[1] if len(sct.monitors) > 1 else sct.monitors[0]
                return int(mon["width"]), int(mon["height"])
        except Exception:
            pass
        if PLATFORM == "win32":
            try:
                import ctypes

                user32 = ctypes.windll.user32
                w = int(user32.GetSystemMetrics(0))
                h = int(user32.GetSystemMetrics(1))
                if w > 0 and h > 0:
                    return w, h
            except Exception:
                pass
        return fallback_w, fallback_h

    def _start(self, req):
        width = int(req.get("width") or 1280)
        height = int(req.get("height") or 720)
        if width < 320 or height < 240:
            raise ValueError("width/height must be at least 320x240")

        if PLATFORM in ("win32", "darwin"):
            self._mode = "native"
            self._display = "native"
            self._width, self._height = self._probe_native_resolution(width, height)
            return {
                "ok": True,
                "untrusted": False,
                "mode": self._mode,
                "display": self._display,
                "width": self._width,
                "height": self._height,
            }

        mode = str(req.get("mode") or "virtual").strip().lower()
        if mode not in ("virtual", "attach"):
            raise ValueError(f"invalid desktop mode {mode!r} (want virtual or attach)")

        display = str(req.get("display") or "").strip()
        if not display:
            display = ":99" if mode == "virtual" else ":0"

        if self._display == display and self._mode == mode:
            if mode == "attach" or (self._xvfb is not None and self._xvfb.poll() is None):
                return {
                    "ok": True,
                    "untrusted": False,
                    "mode": self._mode,
                    "display": self._display,
                    "width": self._width,
                    "height": self._height,
                }

        self.close()
        self._mode = mode
        self._display = display
        self._width = width
        self._height = height

        if mode == "virtual":
            xvfb_bin = shutil.which("Xvfb")
            if not xvfb_bin:
                raise RuntimeError("Xvfb is not installed (run deploy/install.sh --with-desktop)")
            self._xvfb = subprocess.Popen(
                [xvfb_bin, display, "-screen", "0", f"{width}x{height}x24", "-nolisten", "tcp"],
                env=_stripped_env(""),
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
            )
            disp_num = display.lstrip(":").split(".")[0]
            sock_path = f"/tmp/.X11-unix/X{disp_num}"
            deadline = time.time() + 5.0
            while time.time() < deadline:
                if self._xvfb.poll() is not None:
                    raise RuntimeError(f"Xvfb exited early with code {self._xvfb.returncode}")
                if os.path.exists(sock_path):
                    break
                time.sleep(0.05)

            openbox_bin = shutil.which("openbox")
            if openbox_bin:
                self._openbox = subprocess.Popen(
                    [openbox_bin],
                    env=self._env(),
                    stdout=subprocess.DEVNULL,
                    stderr=subprocess.DEVNULL,
                )

        return {
            "ok": True,
            "untrusted": False,
            "mode": self._mode,
            "display": self._display,
            "width": self._width,
            "height": self._height,
        }

    def _capture_jpeg(self, quality):
        self._require_display()
        q = max(20, min(95, int(quality or 70)))

        # Primary path on Windows, macOS, and Linux: mss + Pillow.
        try:
            import mss
            from PIL import Image

            if PLATFORM == "linux":
                os.environ["DISPLAY"] = self._display
            with mss.mss() as sct:
                mon = sct.monitors[1] if len(sct.monitors) > 1 else sct.monitors[0]
                raw = sct.grab(mon)
                img = Image.frombytes("RGB", raw.size, raw.bgra, "raw", "BGRX")
                buf = io.BytesIO()
                img.save(buf, format="JPEG", quality=q)
                b64 = base64.b64encode(buf.getvalue()).decode("ascii")
                self._width, self._height = raw.width, raw.height
                return b64, raw.width, raw.height
        except ImportError:
            pass
        except Exception as exc:
            sys.stderr.write(f"desktopd mss capture failed, falling back: {exc}\n")
            sys.stderr.flush()

        fd, tmp_path = tempfile.mkstemp(prefix="locus-desk-", suffix=".jpg")
        os.close(fd)
        try:
            if PLATFORM == "win32":
                ps_script = (
                    "Add-Type -AssemblyName System.Windows.Forms,System.Drawing;"
                    "$b=[System.Windows.Forms.SystemInformation]::PrimaryMonitorSize;"
                    "$bmp=New-Object System.Drawing.Bitmap $b.Width,$b.Height;"
                    "$g=[System.Drawing.Graphics]::FromImage($bmp);"
                    "$g.CopyFromScreen(0,0,0,0,$bmp.Size);"
                    f"$bmp.Save('{tmp_path.replace(chr(39), chr(39)*2)}',[System.Drawing.Imaging.ImageFormat]::Jpeg);"
                    "$g.Dispose();$bmp.Dispose();"
                )
                proc = subprocess.run(
                    ["powershell", "-NoProfile", "-NonInteractive", "-Command", ps_script],
                    env=self._env(),
                    stdout=subprocess.DEVNULL,
                    stderr=subprocess.PIPE,
                    text=True,
                    timeout=15,
                )
                if proc.returncode != 0:
                    raise RuntimeError((proc.stderr or "").strip() or "PowerShell screenshot failed")
            elif PLATFORM == "darwin":
                sc = shutil.which("screencapture")
                if not sc:
                    raise RuntimeError("screencapture not found (install mss+Pillow)")
                proc = subprocess.run(
                    [sc, "-x", "-t", "jpg", tmp_path],
                    env=self._env(),
                    stdout=subprocess.DEVNULL,
                    stderr=subprocess.PIPE,
                    text=True,
                    timeout=10,
                )
                if proc.returncode != 0:
                    raise RuntimeError((proc.stderr or "").strip() or "screencapture failed")
            else:
                scrot_bin = shutil.which("scrot")
                import_bin = shutil.which("import")
                if not scrot_bin and not import_bin:
                    raise RuntimeError("no screenshot backend found (install mss+Pillow or scrot)")
                cmd = (
                    [scrot_bin, "-o", "-q", str(q), tmp_path]
                    if scrot_bin
                    else [import_bin, "-window", "root", "-quality", str(q), tmp_path]
                )
                proc = subprocess.run(
                    cmd,
                    env=self._env(),
                    stdout=subprocess.DEVNULL,
                    stderr=subprocess.PIPE,
                    text=True,
                    timeout=10,
                )
                if proc.returncode != 0:
                    raise RuntimeError((proc.stderr or "").strip() or f"capture exited {proc.returncode}")

            with open(tmp_path, "rb") as f:
                b64 = base64.b64encode(f.read()).decode("ascii")
            return b64, self._width, self._height
        finally:
            try:
                os.unlink(tmp_path)
            except OSError:
                pass

    # --- Cross-platform input dispatch ---

    def _get_pointer(self):
        if PLATFORM == "win32":
            import ctypes
            from ctypes import wintypes

            pt = wintypes.POINT()
            if not ctypes.windll.user32.GetCursorPos(ctypes.byref(pt)):
                raise RuntimeError("GetCursorPos failed")
            return int(pt.x), int(pt.y)
        if PLATFORM == "darwin":
            import Quartz

            ev = Quartz.CGEventCreate(None)
            loc = Quartz.CGEventGetLocation(ev)
            return int(round(loc.x)), int(round(loc.y))
        self._require_display()
        xdotool = shutil.which("xdotool")
        if not xdotool:
            raise RuntimeError("xdotool is not installed")
        proc = subprocess.run(
            [xdotool, "getmouselocation", "--shell"],
            env=self._env(),
            stdout=subprocess.PIPE,
            stderr=subprocess.PIPE,
            text=True,
            timeout=5,
        )
        if proc.returncode != 0:
            raise RuntimeError((proc.stderr or "").strip() or "getmouselocation failed")
        coords = {}
        for line in proc.stdout.splitlines():
            if "=" in line:
                k, v = line.split("=", 1)
                coords[k.strip()] = v.strip()
        return int(coords.get("X", 0)), int(coords.get("Y", 0))

    def _click(self, x, y, button, clicks):
        self._require_display()
        px = _to_pixel(x, self._width)
        py = _to_pixel(y, self._height)
        if PLATFORM == "win32":
            import ctypes

            user32 = ctypes.windll.user32
            user32.SetCursorPos(px, py)
            down, up = {1: (0x0002, 0x0004), 2: (0x0020, 0x0040), 3: (0x0008, 0x0010)}.get(button, (0x0002, 0x0004))
            for _ in range(clicks):
                user32.mouse_event(down, 0, 0, 0, 0)
                user32.mouse_event(up, 0, 0, 0, 0)
            return
        if PLATFORM == "darwin":
            try:
                import Quartz

                btn_map = {
                    1: (Quartz.kCGEventLeftMouseDown, Quartz.kCGEventLeftMouseUp, Quartz.kCGMouseButtonLeft),
                    2: (Quartz.kCGEventOtherMouseDown, Quartz.kCGEventOtherMouseUp, Quartz.kCGMouseButtonCenter),
                    3: (Quartz.kCGEventRightMouseDown, Quartz.kCGEventRightMouseUp, Quartz.kCGMouseButtonRight),
                }
                ev_down, ev_up, mb = btn_map.get(button, btn_map[1])
                pt = (px, py)
                for i in range(1, clicks + 1):
                    d = Quartz.CGEventCreateMouseEvent(None, ev_down, pt, mb)
                    u = Quartz.CGEventCreateMouseEvent(None, ev_up, pt, mb)
                    Quartz.CGEventSetIntegerValueField(d, Quartz.kCGMouseEventClickState, i)
                    Quartz.CGEventSetIntegerValueField(u, Quartz.kCGMouseEventClickState, i)
                    Quartz.CGEventPost(Quartz.kCGHIDEventTap, d)
                    Quartz.CGEventPost(Quartz.kCGHIDEventTap, u)
                return
            except ImportError:
                cc = shutil.which("cliclick")
                if cc:
                    verb = "rc" if button == 3 else ("dc" if clicks >= 2 else "c")
                    subprocess.run([cc, f"{verb}:{px},{py}"], env=self._env(), check=True, timeout=10)
                    return
                raise RuntimeError("macOS click requires pyobjc-framework-Quartz or cliclick")
        self._run_xdotool([
            "mousemove", "--sync", str(px), str(py),
            "click", "--repeat", str(clicks), str(button),
        ])

    def _move(self, x, y):
        self._require_display()
        px = _to_pixel(x, self._width)
        py = _to_pixel(y, self._height)
        if PLATFORM == "win32":
            import ctypes

            ctypes.windll.user32.SetCursorPos(px, py)
            return
        if PLATFORM == "darwin":
            try:
                import Quartz

                ev = Quartz.CGEventCreateMouseEvent(None, Quartz.kCGEventMouseMoved, (px, py), Quartz.kCGMouseButtonLeft)
                Quartz.CGEventPost(Quartz.kCGHIDEventTap, ev)
                return
            except ImportError:
                cc = shutil.which("cliclick")
                if cc:
                    subprocess.run([cc, f"m:{px},{py}"], env=self._env(), check=True, timeout=10)
                    return
                raise RuntimeError("macOS move requires pyobjc-framework-Quartz or cliclick")
        self._run_xdotool(["mousemove", "--sync", str(px), str(py)])

    def _drag(self, x1, y1, x2, y2, button):
        self._require_display()
        px1, py1 = _to_pixel(x1, self._width), _to_pixel(y1, self._height)
        px2, py2 = _to_pixel(x2, self._width), _to_pixel(y2, self._height)
        if PLATFORM == "win32":
            import ctypes

            user32 = ctypes.windll.user32
            down, up = {1: (0x0002, 0x0004), 2: (0x0020, 0x0040), 3: (0x0008, 0x0010)}.get(button, (0x0002, 0x0004))
            user32.SetCursorPos(px1, py1)
            user32.mouse_event(down, 0, 0, 0, 0)
            time.sleep(0.03)
            user32.SetCursorPos(px2, py2)
            user32.mouse_event(up, 0, 0, 0, 0)
            return
        if PLATFORM == "darwin":
            cc = shutil.which("cliclick")
            if cc:
                subprocess.run([cc, f"dd:{px1},{py1}", f"dm:{px2},{py2}", f"du:{px2},{py2}"], env=self._env(), check=True, timeout=10)
                return
            raise RuntimeError("macOS drag requires cliclick")
        self._run_xdotool([
            "mousemove", "--sync", str(px1), str(py1),
            "mousedown", str(button),
            "mousemove", "--sync", str(px2), str(py2),
            "mouseup", str(button),
        ])

    def _scroll(self, dx, dy):
        self._require_display()
        if PLATFORM == "win32":
            import ctypes

            user32 = ctypes.windll.user32
            if dy != 0:
                delta = -int(dy) if abs(dy) >= 1 else (-120 if dy > 0 else 120)
                user32.mouse_event(0x0800, 0, 0, delta, 0)
            if dx != 0:
                delta = int(dx) if abs(dx) >= 1 else (120 if dx > 0 else -120)
                user32.mouse_event(0x1000, 0, 0, delta, 0)
            return
        if PLATFORM == "darwin":
            import Quartz

            sy = -int(round(dy / 40)) if dy != 0 else 0
            sx = -int(round(dx / 40)) if dx != 0 else 0
            ev = Quartz.CGEventCreateScrollWheelEvent(None, Quartz.kCGScrollEventUnitLine, 2, sy, sx)
            Quartz.CGEventPost(Quartz.kCGHIDEventTap, ev)
            return
        if dy != 0:
            btn = "5" if dy > 0 else "4"
            steps = max(1, min(10, int(abs(dy) / 100) or 3))
            self._run_xdotool(["click", "--repeat", str(steps), btn])
        if dx != 0:
            btn = "7" if dx > 0 else "6"
            steps = max(1, min(10, int(abs(dx) / 100) or 3))
            self._run_xdotool(["click", "--repeat", str(steps), btn])

    def _type_text(self, text):
        self._require_display()
        if not text:
            return
        if PLATFORM == "win32":
            _win32_send_unicode_text(text)
            return
        if PLATFORM == "darwin":
            escaped = text.replace("\\", "\\\\").replace('"', '\\"')
            subprocess.run(
                ["osascript", "-e", f'tell application "System Events" to keystroke "{escaped}"'],
                env=self._env(),
                stdout=subprocess.DEVNULL,
                stderr=subprocess.PIPE,
                check=True,
                timeout=10,
            )
            return
        self._run_xdotool(["type", "--clearmodifiers", "--delay", "12", "--", text])

    def _send_key(self, combo):
        self._require_display()
        if PLATFORM == "win32":
            _win32_send_key_combo(combo)
            return
        if PLATFORM == "darwin":
            parts = [p.strip().lower() for p in combo.split("+") if p.strip()]
            mods = []
            key = parts[-1] if parts else ""
            for m in parts[:-1]:
                if m in ("ctrl", "control"):
                    mods.append("control down")
                elif m in ("cmd", "super", "meta", "command"):
                    mods.append("command down")
                elif m in ("alt", "option"):
                    mods.append("option down")
                elif m == "shift":
                    mods.append("shift down")
            using = f" using {{{', '.join(mods)}}}" if mods else ""
            if key in _DARWIN_KEYCODES:
                script = f'tell application "System Events" to key code {_DARWIN_KEYCODES[key]}{using}'
            else:
                escaped = key.replace("\\", "\\\\").replace('"', '\\"')
                script = f'tell application "System Events" to keystroke "{escaped}"{using}'
            subprocess.run(["osascript", "-e", script], env=self._env(), check=True, timeout=10)
            return
        self._run_xdotool(["key", "--clearmodifiers", "--", combo])

    def _launch(self, app, raw_args):
        self._require_display()
        args = [str(a) for a in (raw_args or []) if isinstance(a, (str, int, float))]
        if PLATFORM == "win32":
            norm = app.lower().removesuffix(".exe")
            if norm not in WIN32_ALLOWED_APPS:
                return False, f"app {app!r} is not in Windows allowlist"
            subprocess.Popen(
                [norm] + args,
                env=self._env(),
                stdin=subprocess.DEVNULL,
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
            )
            return True, ""
        if PLATFORM == "darwin":
            if app not in DARWIN_ALLOWED_APPS:
                return False, f"app {app!r} is not in macOS allowlist"
            cmd = ["open", "-a", app] + (["--args"] + args if args else [])
            subprocess.Popen(
                cmd,
                env=self._env(),
                stdin=subprocess.DEVNULL,
                stdout=subprocess.DEVNULL,
                stderr=subprocess.DEVNULL,
                start_new_session=True,
            )
            return True, ""
        if app not in LINUX_ALLOWED_APPS:
            return False, f"app {app!r} is not in allowlist"
        app_bin = shutil.which(app)
        if not app_bin:
            return False, f"app {app!r} is not installed on host"
        subprocess.Popen(
            [app_bin] + args,
            env=self._env(),
            stdin=subprocess.DEVNULL,
            stdout=subprocess.DEVNULL,
            stderr=subprocess.DEVNULL,
            start_new_session=True,
        )
        return True, ""

    def close(self):
        for attr in ("_openbox", "_xvfb"):
            proc = getattr(self, attr, None)
            if proc is not None and proc.poll() is None:
                try:
                    proc.terminate()
                    proc.wait(timeout=2)
                except Exception:
                    try:
                        proc.kill()
                    except Exception:
                        pass
            setattr(self, attr, None)
        self._display = ""
        self._states.clear()

    def handle(self, req):
        req_id = req.get("id", "")
        op = req.get("op", "")

        if op == "ping":
            return {"id": req_id, "ok": True, "untrusted": False, "pid": os.getpid(), "platform": PLATFORM}

        if op == "env_keys":
            return {"id": req_id, "ok": True, "untrusted": False, "keys": sorted(os.environ.keys())}

        if op == "close":
            self.close()
            return {"id": req_id, "ok": True, "untrusted": False, "closed": True}

        if op == "start":
            res = self._start(req)
            res["id"] = req_id
            return res

        if op in ("screenshot", "frame"):
            b64, w, h = self._capture_jpeg(req.get("quality", 70))
            self._width, self._height = int(w), int(h)
            state_id, geom = self._record_state(self._width, self._height)
            resp = {
                "id": req_id,
                "ok": True,
                "untrusted": True,
                "display": self._display,
                "jpeg_base64": b64,
                "width": self._width,
                "height": self._height,
                "state_id": state_id,
                "display_geometry": geom,
            }
            try:
                cx, cy = self._get_pointer()
                resp["cursor"] = {"x": int(cx), "y": int(cy), "included": False}
            except Exception:
                pass
            return resp

        if op == "pointer":
            x, y = self._get_pointer()
            return {"id": req_id, "ok": True, "untrusted": False, "x": x, "y": y}

        if op in ("click", "move", "drag", "scroll", "type", "key"):
            state_id = str(req.get("state_id") or "").strip()
            valid, err_code, err_msg = self._validate_state(state_id)
            if not valid:
                return {
                    "id": req_id,
                    "ok": False,
                    "untrusted": False,
                    "error_code": err_code,
                    "error": err_msg,
                }

        if op == "click":
            self._click(req.get("x", 0), req.get("y", 0), int(req.get("button") or 1), max(1, min(3, int(req.get("clicks") or 1))))
            return {"id": req_id, "ok": True, "untrusted": False}

        if op == "move":
            self._move(req.get("x", 0), req.get("y", 0))
            return {"id": req_id, "ok": True, "untrusted": False}

        if op == "drag":
            self._drag(req.get("x1", 0), req.get("y1", 0), req.get("x2", 0), req.get("y2", 0), int(req.get("button") or 1))
            return {"id": req_id, "ok": True, "untrusted": False}

        if op == "scroll":
            self._scroll(float(req.get("dx", 0)), float(req.get("dy", 0)))
            return {"id": req_id, "ok": True, "untrusted": False}

        if op == "type":
            self._type_text(str(req.get("text") or ""))
            return {"id": req_id, "ok": True, "untrusted": False}

        if op == "key":
            combo = str(req.get("combo") or "").strip()
            if not combo:
                raise ValueError("missing required 'combo'")
            self._send_key(combo)
            return {"id": req_id, "ok": True, "untrusted": False}

        if op == "launch":
            app = str(req.get("app") or "").strip()
            ok, err = self._launch(app, req.get("args") or [])
            if not ok:
                return {"id": req_id, "ok": False, "untrusted": False, "error": err}
            return {"id": req_id, "ok": True, "untrusted": False, "display": self._display}

        if op == "inject_secret":
            # Invariant 7: Never log, echo, or return the secret value.
            self._type_text(str(req.get("value") or ""))
            return {"id": req_id, "ok": True, "untrusted": False, "injected": True}

        return {"id": req_id, "ok": False, "untrusted": False, "error": f"unknown op {op!r}"}


def main():
    worker = DesktopWorker()

    def _shutdown(_signum, _frame):
        worker.close()
        sys.exit(0)

    signal.signal(signal.SIGTERM, _shutdown)
    signal.signal(signal.SIGINT, _shutdown)

    try:
        for line in sys.stdin:
            line = line.strip()
            if not line:
                continue
            req_id = ""
            try:
                req = json.loads(line)
                req_id = req.get("id", "") if isinstance(req, dict) else ""
                resp = worker.handle(req)
            except Exception as exc:
                resp = {"id": req_id, "ok": False, "untrusted": False, "error": str(exc)}
            sys.stdout.write(json.dumps(resp) + "\n")
            sys.stdout.flush()
    finally:
        worker.close()


if __name__ == "__main__":
    main()
