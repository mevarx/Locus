#!/usr/bin/env python3
"""Locus browserd worker: Camoucat + Playwright NDJSON stdio server.

Invariants enforced:
- stdout carries ONLY NDJSON responses (warnings are redirected to stderr).
- Zero secrets are echoed or logged (inject_secret never logs its value).
- Frames are captured strictly on explicit `frame` ops (0 FPS when streaming is off).
- All page/DOM-bearing responses carry `"untrusted": true`.
"""

import base64
import json
import os
import signal
import sys
import warnings

# Ensure Camoucat warnings (e.g. LeakWarning) never pollute NDJSON stdout.
def _showwarning(message, category, filename, lineno, file=None, line=None):
    target = sys.stderr
    try:
        target.write(warnings.formatwarning(message, category, filename, lineno, line))
        target.flush()
    except Exception:
        pass


warnings.showwarning = _showwarning

VIEWPORT_W = 1280
VIEWPORT_H = 720
MAX_TEXT_CHARS = 4000


class BrowserWorker:
    def __init__(self):
        self._cm = None
        self._browser = None
        self._page = None

    def ensure_page(self):
        if self._page is not None:
            return self._page
        from camoucat.sync_api import Camoucat

        self._cm = Camoucat(headless=True, i_know_what_im_doing=True)
        self._browser = self._cm.__enter__()
        self._page = self._browser.new_page(
            viewport={"width": VIEWPORT_W, "height": VIEWPORT_H}
        )
        return self._page

    def close(self):
        if self._cm is not None:
            try:
                self._cm.__exit__(None, None, None)
            except Exception:
                pass
        self._cm = None
        self._browser = None
        self._page = None

    def _live_url(self, page):
        try:
            u = page.evaluate("() => location.href")
            if u:
                return str(u)
        except Exception:
            pass
        try:
            return page.url or ""
        except Exception:
            return ""

    def _page_summary(self, page):
        url = self._live_url(page)
        try:
            title = page.title() or ""
        except Exception:
            title = ""
        try:
            text = page.evaluate(
                r"""(maxChars) => {
                    const SKIP_TAGS = new Set(['SCRIPT', 'STYLE', 'NOSCRIPT', 'SVG', 'TEMPLATE', 'IFRAME']);
                    const BLOCK_TAGS = new Set(['P', 'DIV', 'LI', 'TR', 'BR', 'H1', 'H2', 'H3', 'H4', 'H5', 'H6', 'SECTION', 'ARTICLE']);
                    const isHidden = (el) => {
                        if (!el || el.nodeType !== 1) return false;
                        if (SKIP_TAGS.has(el.tagName)) return true;
                        if (el.hasAttribute('hidden') || el.getAttribute('aria-hidden') === 'true') return true;
                        const st = window.getComputedStyle(el);
                        if (!st) return false;
                        if (st.display === 'none' || st.visibility === 'hidden') return true;
                        if (parseFloat(st.opacity) === 0 || st.fontSize === '0px') return true;
                        return false;
                    };
                    const out = [];
                    let total = 0;
                    const walk = (node) => {
                        if (total >= maxChars || !node) return;
                        if (node.nodeType === 3) {
                            const t = (node.nodeValue || '').replace(/[\u200B-\u200F\u202A-\u202E\u2060-\u2069\uFEFF]/g, '').replace(/\s+/g, ' ').trim();
                            if (t) {
                                out.push(t);
                                total += t.length + 1;
                            }
                            return;
                        }
                        if (node.nodeType !== 1 || isHidden(node)) return;
                        const isBlock = BLOCK_TAGS.has(node.tagName);
                        for (const ch of node.childNodes) {
                            walk(ch);
                            if (total >= maxChars) break;
                        }
                        if (isBlock && out.length && out[out.length - 1] !== '\n') {
                            out.push('\n');
                            total += 1;
                        }
                    };
                    walk(document.body);
                    return out.join(' ').replace(/ *\n */g, '\n').replace(/\n{3,}/g, '\n\n').trim().slice(0, maxChars);
                }""",
                MAX_TEXT_CHARS,
            ) or ""
        except Exception:
            text = ""
        try:
            gate = page.evaluate(
                """() => {
                    const hasPwd = !!document.querySelector('input[type="password"]');
                    const hasCaptchaEl = !!document.querySelector('[data-captcha], #captcha, .g-recaptcha, .h-captcha, .cf-turnstile');
                    const bodyText = (document.body ? document.body.innerText : '').toLowerCase();
                    const hasCaptchaText = bodyText.includes('captcha') || bodyText.includes('verify you are human');
                    const hasCaptcha = hasCaptchaEl || hasCaptchaText;
                    if (hasPwd && hasCaptcha) return 'login+captcha';
                    if (hasPwd) return 'login';
                    if (hasCaptcha) return 'captcha';
                    return '';
                }"""
            ) or ""
        except Exception:
            gate = ""
        return url, title, text, gate

    def handle(self, req):
        req_id = req.get("id", "")
        op = req.get("op", "")

        if op == "ping":
            return {"id": req_id, "ok": True, "untrusted": False, "pid": os.getpid()}

        if op == "env_keys":
            # Diagnostic op returning only env key names (never secret values) for isolation tests.
            return {"id": req_id, "ok": True, "untrusted": False, "keys": sorted(os.environ.keys())}

        if op == "close":
            self.close()
            return {"id": req_id, "ok": True, "untrusted": False, "closed": True}

        if op == "open":
            url = req.get("url", "")
            if not url:
                return {"id": req_id, "ok": False, "untrusted": True, "error": "missing url"}
            page = self.ensure_page()
            page.goto(url, wait_until="domcontentloaded", timeout=20000)
            cur_url, title, text, gate = self._page_summary(page)
            return {
                "id": req_id,
                "ok": True,
                "untrusted": True,
                "url": cur_url,
                "title": title,
                "text": text,
                "detected_gate": gate,
            }

        if op == "snapshot":
            page = self.ensure_page()
            cur_url = self._live_url(page)
            try:
                title = page.title() or ""
            except Exception:
                title = ""
            snap_data = page.evaluate(
                r"""() => {
                    const MAX_NODES = 120;
                    const SKIP_TAGS = new Set(['SCRIPT', 'STYLE', 'NOSCRIPT', 'SVG', 'TEMPLATE']);
                    const isHidden = (el) => {
                        if (!el || el.nodeType !== 1) return true;
                        let cur = el;
                        while (cur && cur.nodeType === 1) {
                            if (SKIP_TAGS.has(cur.tagName)) return true;
                            if (cur.hasAttribute('hidden') || cur.getAttribute('aria-hidden') === 'true') return true;
                            const st = window.getComputedStyle(cur);
                            if (st && (st.display === 'none' || st.visibility === 'hidden' || parseFloat(st.opacity) === 0 || st.fontSize === '0px')) return true;
                            cur = cur.parentElement;
                        }
                        return false;
                    };
                    const roleOf = (el) => {
                        const r = el.getAttribute('role');
                        if (r) return r.toLowerCase();
                        const tag = el.tagName.toLowerCase();
                        if (tag === 'a') return 'link';
                        if (tag === 'button') return 'button';
                        if (tag === 'textarea') return 'textbox';
                        if (tag === 'select') return 'combobox';
                        if (/^h[1-6]$/.test(tag)) return 'heading';
                        if (tag === 'input') {
                            const tp = (el.getAttribute('type') || 'text').toLowerCase();
                            if (tp === 'checkbox') return 'checkbox';
                            if (tp === 'radio') return 'radio';
                            if (tp === 'submit' || tp === 'button') return 'button';
                            return 'textbox';
                        }
                        return tag;
                    };
                    const sel = 'h1, h2, h3, a[href], button, input, textarea, select, [role="button"], [role="link"], [role="textbox"], [role="checkbox"], [role="radio"], [role="tab"], [role="menuitem"]';
                    const els = Array.from(document.querySelectorAll(sel));
                    const lines = [];
                    let idx = 0;
                    for (const el of els) {
                        if (idx >= MAX_NODES) break;
                        if (isHidden(el)) continue;
                        const rect = el.getBoundingClientRect();
                        if (rect.width === 0 && rect.height === 0) continue;
                        const role = roleOf(el);
                        const isPwd = el.tagName === 'INPUT' && (((el.getAttribute('type') || '').toLowerCase() === 'password') || (el.getAttribute('autocomplete') || '').toLowerCase().includes('password'));
                        const labelRaw = (el.getAttribute('aria-label') || el.getAttribute('placeholder') || el.getAttribute('title') || el.innerText || el.getAttribute('name') || '').replace(/[\u200B-\u200F\u202A-\u202E\u2060-\u2069\uFEFF]/g, '').replace(/\s+/g, ' ').trim().slice(0, 80);
                        const ref = 'e' + idx;
                        if (role !== 'heading') el.setAttribute('data-locus-ref', ref);
                        let line = ref + ':' + role;
                        if (labelRaw) line += ' "' + labelRaw.replace(/"/g, "'") + '"';
                        if (isPwd) {
                            line += ' "••••••••"';
                        } else if (el.tagName === 'INPUT' || el.tagName === 'TEXTAREA') {
                            const val = (el.value || '').trim().slice(0, 60);
                            if (val) line += ' val="' + val.replace(/"/g, "'") + '"';
                        }
                        if (el.disabled) line += ' [disabled]';
                        lines.push(line);
                        idx++;
                    }
                    return { snapshot: lines.join('\n'), ref_count: idx };
                }"""
            )
            return {
                "id": req_id,
                "ok": True,
                "untrusted": True,
                "url": cur_url,
                "title": title,
                "snapshot": snap_data.get("snapshot", ""),
                "ref_count": snap_data.get("ref_count", 0),
            }

        if op == "interact":
            page = self.ensure_page()
            action = req.get("action", "")
            selector = req.get("element_id", "")
            if selector and selector.startswith("e") and selector[1:].isdigit():
                selector = f'[data-locus-ref="{selector}"]'
            value = req.get("value", "")
            if action == "click":
                if selector:
                    page.locator(selector).first.click(timeout=10000)
                else:
                    px = float(req.get("x", 0.5)) * VIEWPORT_W
                    py = float(req.get("y", 0.5)) * VIEWPORT_H
                    page.mouse.click(px, py)
            elif action in ("fill", "type"):
                if selector:
                    loc = page.locator(selector).first
                    if action == "fill":
                        loc.fill(str(value), timeout=10000)
                    else:
                        loc.click(timeout=10000)
                        page.keyboard.type(str(value))
                else:
                    page.keyboard.type(str(value))
            elif action == "scroll":
                dx = float(req.get("dx", 0))
                dy = float(req.get("dy", 300))
                page.mouse.wheel(dx, dy)
            elif action == "key":
                page.keyboard.press(str(value))
            else:
                return {"id": req_id, "ok": False, "untrusted": True, "error": f"unsupported action: {action}"}

            try:
                page.wait_for_load_state("domcontentloaded", timeout=5000)
            except Exception:
                pass
            cur_url, title, text, gate = self._page_summary(page)
            return {
                "id": req_id,
                "ok": True,
                "untrusted": True,
                "url": cur_url,
                "title": title,
                "text": text,
                "detected_gate": gate,
            }

        if op == "collect":
            page = self.ensure_page()
            schema = req.get("schema") or {}
            out_file = req.get("out_file", "")
            if not out_file:
                return {"id": req_id, "ok": False, "untrusted": True, "error": "missing out_file"}
            item_sel = schema.get("item_selector", "")
            fields = schema.get("fields") or {}
            items = []
            if item_sel:
                locs = page.locator(item_sel)
                count = locs.count()
                for i in range(count):
                    el = locs.nth(i)
                    if fields:
                        row = {}
                        for k, fsel in fields.items():
                            try:
                                if fsel in ("", ".", "self"):
                                    row[k] = (el.inner_text() or "").strip()
                                else:
                                    row[k] = (el.locator(fsel).first.inner_text() or "").strip()
                            except Exception:
                                row[k] = ""
                        items.append(row)
                    else:
                        items.append({"text": (el.inner_text() or "").strip()})
            else:
                _, _, text, _ = self._page_summary(page)
                items.append({"text": text})

            parent = os.path.dirname(out_file)
            if parent:
                os.makedirs(parent, exist_ok=True)
            live_url = self._live_url(page)
            with open(out_file, "w", encoding="utf-8") as f:
                json.dump({"url": live_url, "count": len(items), "items": items}, f, indent=2)
            return {
                "id": req_id,
                "ok": True,
                "untrusted": True,
                "url": live_url,
                "out_file": out_file,
                "count": len(items),
            }

        if op == "handoff":
            page = self.ensure_page()
            cur_url, title, _, gate = self._page_summary(page)
            return {
                "id": req_id,
                "ok": True,
                "untrusted": True,
                "handoff": True,
                "reason": req.get("reason", "manual_review"),
                "url": cur_url,
                "title": title,
                "detected_gate": gate,
            }

        if op == "frame":
            page = self.ensure_page()
            quality = int(req.get("quality", 60))
            if quality < 10 or quality > 95:
                quality = 60
            jpg = page.screenshot(type="jpeg", quality=quality)
            b64 = base64.b64encode(jpg).decode("ascii")
            return {
                "id": req_id,
                "ok": True,
                "untrusted": True,
                "url": self._live_url(page),
                "jpeg_base64": b64,
                "width": VIEWPORT_W,
                "height": VIEWPORT_H,
            }

        if op == "input":
            page = self.ensure_page()
            inp_type = req.get("type", "")
            if inp_type == "tap":
                px = float(req.get("x", 0.5)) * VIEWPORT_W
                py = float(req.get("y", 0.5)) * VIEWPORT_H
                page.mouse.click(px, py)
            elif inp_type == "type":
                page.keyboard.type(str(req.get("text", "")))
            elif inp_type == "scroll":
                dx = float(req.get("dx", 0))
                dy = float(req.get("dy", 300))
                page.mouse.wheel(dx, dy)
            else:
                return {"id": req_id, "ok": False, "untrusted": True, "error": f"unsupported input type: {inp_type}"}
            try:
                page.wait_for_load_state("domcontentloaded", timeout=3000)
            except Exception:
                pass
            cur_url, title, _, gate = self._page_summary(page)
            return {
                "id": req_id,
                "ok": True,
                "untrusted": True,
                "url": cur_url,
                "title": title,
                "detected_gate": gate,
            }

        if op == "inject_secret":
            page = self.ensure_page()
            selector = req.get("selector", "")
            secret_value = str(req.get("value", ""))
            # Never log or echo secret_value.
            if selector:
                page.locator(selector).first.fill(secret_value, timeout=10000)
            else:
                page.keyboard.insert_text(secret_value)
            del secret_value
            return {
                "id": req_id,
                "ok": True,
                "untrusted": True,
                "injected": True,
            }

        return {"id": req_id, "ok": False, "untrusted": True, "error": f"unknown op: {op}"}


def main():
    worker = BrowserWorker()

    def _sig_handler(_signum, _frame):
        worker.close()
        sys.exit(0)

    signal.signal(signal.SIGTERM, _sig_handler)
    signal.signal(signal.SIGINT, _sig_handler)

    try:
        for line in sys.stdin:
            raw = line.strip()
            if not raw:
                continue
            try:
                req = json.loads(raw)
            except Exception as exc:
                resp = {"id": "", "ok": False, "untrusted": True, "error": f"invalid json: {exc}"}
                sys.stdout.write(json.dumps(resp) + "\n")
                sys.stdout.flush()
                continue

            req_id = req.get("id", "")
            try:
                resp = worker.handle(req)
            except Exception as exc:
                # Avoid leaking request values in error strings for secret ops.
                err_msg = "secret injection failed" if req.get("op") == "inject_secret" else str(exc)
                resp = {"id": req_id, "ok": False, "untrusted": True, "error": err_msg}

            sys.stdout.write(json.dumps(resp) + "\n")
            sys.stdout.flush()
            if req.get("op") == "close":
                break
    finally:
        worker.close()


if __name__ == "__main__":
    main()
