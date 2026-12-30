// Power panel: full chassis control (On / ACPI shutdown / Off / Reset / Cycle)
// over the /control WebSocket → IPMI. A coloured state dot polls the host while the
// panel is open and recovers on its own after a power command.
//
// Below the power actions sits a BMC section (BMC cold/warm reset, chassis
// identify, boot device override). Those operations exist only on the IPMI
// power path — IVTP has no equivalent — so the section stays hidden until a
// power.status reply carries the server's ipmi capability flag.

import { mkButton, mkPanel, mkHeading, mkActionButton } from "./dom.js";
import { register } from "./panel.js";
import { send, onMessage, onOpen } from "./control-socket.js";

const POWER_SVG = "app/images/power.svg";

// JViewer's six entries map onto five distinct IPMI chassis commands ("Power Off"
// and "Immediate Shutdown" are the same hard power-down).
// prettier-ignore
const POWER_ACTIONS = [
  { act: "on",    label: "Power On",    confirm: false },
  { act: "acpi",  label: "Shutdown",    confirm: true  },
  { act: "off",   label: "Power Off",   confirm: true  },
  { act: "reset", label: "Reset",       confirm: true  },
  { act: "cycle", label: "Power Cycle", confirm: true  },
];

const POWER_POLL_MS = 5000;

let lastPowerState = null; // "on" | "off" — last confirmed host power state
let pollTimer = null;
let bmcSection = null; // IPMI-only BMC controls; hidden until the server says ipmi

// build constructs the power button + panel and inserts them before `before` in
// `container`. Wires JSON handlers and the open/close-driven status polling.
export function build(container, before) {
  const btn = mkButton("rd450x_power_button", "Power control", POWER_SVG);
  const p = mkPanel("rd450x_power");

  p.panel.appendChild(mkHeading(POWER_SVG, "Power"));

  for (const a of POWER_ACTIONS) {
    p.panel.appendChild(
      mkActionButton(a.label, () => {
        if (a.confirm && !window.confirm(`Send power "${a.label}" to the host?`))
          return;
        setStatus("Sending…", "pending");
        send({ type: "power", action: a.act });
      }),
    );
  }

  bmcSection = buildBMCSection();
  bmcSection.style.display = "none"; // shown by the first ipmi-flagged status reply
  p.panel.appendChild(bmcSection);

  const st = document.createElement("div");
  st.className = "rd450x_status";
  st.id = "rd450x_power_status";
  st.setAttribute("data-state", "unknown");
  renderStatus(st, "…");
  p.panel.appendChild(st);

  container.insertBefore(btn, before);
  container.insertBefore(p.wrap, before);

  register({
    panel: p.panel,
    btn,
    ids: ["rd450x_power", "rd450x_power_button"],
    onOpen: startPolling,
    onClose: stopPolling,
  });

  // JSON replies from the bridge.
  onMessage("power.status", (m) => {
    // BMC controls exist only on the IPMI power path; the server flags that
    // capability on every status reply.
    if (bmcSection) bmcSection.style.display = m.ipmi ? "" : "none";
    if (m.ok) {
      lastPowerState = m.on ? "on" : "off";
      setStatus(m.on ? "On" : "Off", lastPowerState);
    } else if (m.error !== "unavailable" && lastPowerState) {
      // Transient query failure (BMC briefly busy after a power command) — keep the
      // last known state visible; the next poll will refresh it.
      setStatus(lastPowerState === "on" ? "On" : "Off", lastPowerState, m.error);
    } else {
      setStatus("Unavailable", "unknown", m.error);
    }
  });
  onMessage("power.result", (m) => {
    if (m.ok) {
      setStatus(`Sent: ${m.action}`, "pending");
      setTimeout(refresh, 3000); // let the chassis settle
    } else {
      setStatus("Failed", "unknown", m.error);
    }
  });
  onMessage("bmc.result", (m) => {
    if (m.ok) {
      const label =
        m.action === "identify"
          ? "Identify LED on"
          : `BMC ${m.action === "cold-reset" ? "cold" : "warm"} reset — video drops while it reboots`;
      setStatus(label, "pending");
      setTimeout(refresh, 5000);
    } else {
      setStatus("Failed", "unknown", m.error);
    }
  });
  onMessage("boot.result", (m) => {
    if (m.ok) {
      setStatus(`Boot device: ${m.action}`, "pending");
    } else {
      setStatus("Failed", "unknown", m.error);
    }
  });

  // Refresh once on (re)connect so the dot is correct even when the panel is shut.
  onOpen(refresh);
}

// buildBMCSection constructs the IPMI-only BMC controls: management-controller
// reset (cold = full restart, the fix for a wedged KVM capture pipeline; warm
// = firmware only), chassis identify LED, and the boot device override.
function buildBMCSection() {
  const sec = document.createElement("div");
  sec.className = "rd450x_bmc";
  sec.appendChild(mkHeading(POWER_SVG, "BMC"));

  const resets = [
    {
      act: "cold-reset",
      label: "BMC Cold Reset",
      confirm:
        "Cold-reset the BMC? The host keeps running, but video and BMC " +
        "access drop for ~1-2 minutes while the card reboots.",
    },
    {
      act: "warm-reset",
      label: "BMC Warm Reset",
      confirm:
        "Warm-reset the BMC firmware? The host keeps running, but video " +
        "and BMC access drop briefly while it restarts.",
    },
  ];
  for (const a of resets) {
    sec.appendChild(
      mkActionButton(a.label, () => {
        if (!window.confirm(a.confirm)) return;
        setStatus("Sending…", "pending");
        send({ type: "bmc", action: a.act });
      }),
    );
  }
  sec.appendChild(
    mkActionButton("Identify LED (30s)", () => {
      setStatus("Sending…", "pending");
      send({ type: "bmc", action: "identify", seconds: 30 });
    }),
  );

  // Boot device override: applies to the next boot, or every boot when
  // Persistent is checked. "Default" clears the override.
  const bootSel = document.createElement("select");
  bootSel.title = "Boot device override";
  for (const [value, label] of [
    ["default", "Boot: Default"],
    ["pxe", "Boot: PXE"],
    ["disk", "Boot: Hard disk"],
    ["cd", "Boot: CD-ROM"],
    ["bios", "Boot: BIOS setup"],
  ]) {
    const opt = document.createElement("option");
    opt.value = value;
    opt.textContent = label;
    bootSel.appendChild(opt);
  }
  sec.appendChild(bootSel);

  const persistRow = document.createElement("label");
  persistRow.className = "rd450x_boot_row";
  const persist = document.createElement("input");
  persist.type = "checkbox";
  persistRow.appendChild(persist);
  persistRow.appendChild(document.createTextNode("Persistent (every boot)"));
  sec.appendChild(persistRow);

  sec.appendChild(
    mkActionButton("Set Boot Device", () => {
      setStatus("Sending…", "pending");
      send({ type: "boot", device: bootSel.value, persist: persist.checked });
    }),
  );
  return sec;
}

function refresh() {
  send({ type: "power.status" });
}

// Live status: poll while the panel is open so the dot tracks the host and recovers
// on its own after a power command. Polling stops when the panel closes — no need to
// probe the fragile BMC when no one is looking.
function startPolling() {
  refresh();
  if (pollTimer) clearInterval(pollTimer);
  pollTimer = setInterval(refresh, POWER_POLL_MS);
}

function stopPolling() {
  if (!pollTimer) return;
  clearInterval(pollTimer);
  pollTimer = null;
}

// setStatus updates the dot+label. state ∈ on|off|pending|unknown. Optional detail
// (e.g. an error) goes into the tooltip only — never innerHTML — to avoid XSS if the
// server ever echoes user-influenced text.
function setStatus(label, state, detail) {
  const e = document.getElementById("rd450x_power_status");
  if (!e) return;
  e.setAttribute("data-state", state ?? "unknown");
  e.title = detail ?? "";
  renderStatus(e, label);
}

// renderStatus paints a static dot + a text-node label into a status element.
function renderStatus(el, label) {
  el.textContent = "";
  const dot = document.createElement("span");
  dot.className = "rd450x_dot";
  el.appendChild(dot);
  el.appendChild(document.createTextNode(" " + label));
}
