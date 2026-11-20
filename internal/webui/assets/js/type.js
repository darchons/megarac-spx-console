// Type panel: prompt for text and send it to the host as keystrokes, in the
// spirit of Intel AMT's "Type" feature.
//
// The text rides the out-of-band /control WebSocket as a {type:"type"} JSON
// message; the server hands it to the same HID sink that types RFB clipboard
// pastes (internal/kvm/hid.go CutText). That path translates each character
// into a paced USB HID press/release: capital letters and shifted punctuation
// are sent with Shift held, Tab stays Tab, and every line break becomes an
// Enter keystroke. Characters with no fixed US-layout scancode (non-ASCII)
// are skipped by the sink, exactly as with clipboard paste.
//
// The prompt is a multi-line textarea so the user can enter whole commands —
// including their Enter keys — before anything is sent. Nothing is typed
// while the user is still editing; keystrokes go out only on the Type button.

import { mkButton, mkPanel, mkHeading, mkActionButton } from "./dom.js";
import { register } from "./panel.js";
import { send, onMessage } from "./control-socket.js";

// A bold capital "T" as a data-URI toolbar icon (same style as vmedia's disc).
const TYPE_SVG =
  "data:image/svg+xml," +
  encodeURIComponent(
    "<svg xmlns='http://www.w3.org/2000/svg' width='25' height='25' viewBox='0 0 24 24' fill='white'>" +
      "<path d='M3 4h18v4h-7v12h-4V8H3z'/></svg>",
  );

let textArea = null;
let pendingCount = 0; // characters in the in-flight Type request

// build constructs the Type button + panel and inserts them before `before`
// in `container`.
export function build(container, before) {
  const btn = mkButton("rd450x_type_button", "Type text", TYPE_SVG);
  const p = mkPanel("rd450x_type");

  p.panel.appendChild(mkHeading(TYPE_SVG, "Type"));

  textArea = document.createElement("textarea");
  textArea.id = "rd450x_type_text";
  textArea.className = "rd450x_type_text";
  textArea.rows = 6;
  textArea.placeholder = "Text to type on the host…";
  textArea.spellcheck = false;
  textArea.autocomplete = "off";
  textArea.autocapitalize = "off";
  p.panel.appendChild(textArea);

  p.panel.appendChild(mkActionButton("Type", sendText));

  const hint = document.createElement("div");
  hint.className = "rd450x_type_hint";
  hint.textContent =
    "Sent as keystrokes: capitals use Shift, line breaks send Enter. US layout; non-ASCII characters are skipped.";
  p.panel.appendChild(hint);

  const msg = document.createElement("div");
  msg.className = "rd450x_msg";
  msg.id = "rd450x_type_msg";
  p.panel.appendChild(msg);

  container.insertBefore(btn, before);
  container.insertBefore(p.wrap, before);

  register({
    panel: p.panel,
    btn,
    ids: ["rd450x_type", "rd450x_type_button"],
    onOpen: () => textArea.focus(),
  });

  onMessage("type.result", (m) => {
    if (m.ok) {
      const n = pendingCount;
      textArea.value = ""; // clear on success so a stray click can't resend it
      setMsg(`typed ${n} character${n === 1 ? "" : "s"}`);
    } else {
      setMsg("failed: " + (m.error || "unknown error"));
    }
    pendingCount = 0;
  });
}

function sendText() {
  const text = textArea.value;
  if (!text) {
    setMsg("enter text first");
    textArea.focus();
    return;
  }
  pendingCount = [...text].length; // code points, matching the server's rune count
  setMsg("sending…");
  send({ type: "type", text });
}

function setMsg(s) {
  const e = document.getElementById("rd450x_type_msg");
  if (e) e.textContent = s;
}
