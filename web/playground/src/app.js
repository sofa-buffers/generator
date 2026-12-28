import { hexRows, parseHex } from "./hex.js";
import { parsePayload, printPayload } from "./payload.js";
import { fromHash, toHash } from "./share.js";
import defaultsPayload from "../examples/defaults.json" with { type: "text" };
import defaultsSchema from "../examples/defaults.yaml";
import sensorPayload from "../examples/sensor.json" with { type: "text" };
import sensorSchema from "../examples/sensor.yaml";
import typesPayload from "../examples/types.json" with { type: "text" };
import typesSchema from "../examples/types.yaml";

const EXAMPLES = [
  { title: "Sensor reading", schema: sensorSchema, payload: sensorPayload },
  { title: "Default values", schema: defaultsSchema, payload: defaultsPayload },
  { title: "Enums, unions and more", schema: typesSchema, payload: typesPayload, message: "vehicle" },
];

const $ = (id) => document.getElementById(id);
const wide = matchMedia("(min-width: 520px)");

// --- worker ------------------------------------------------------------------

const worker = new Worker(new URL("./worker.js", import.meta.url), { type: "module" });
const waiting = new Map();
let lastId = 0;

worker.onmessage = ({ data: { id, result, error } }) => {
  const { resolve, reject } = waiting.get(id);
  waiting.delete(id);
  if (error === undefined) resolve(result);
  else reject(new Error(error));
};
worker.onerror = () => {
  for (const { reject } of waiting.values()) reject(new Error("the generator could not be started in this browser"));
  waiting.clear();
};

function ask(action, args) {
  return new Promise((resolve, reject) => {
    waiting.set(++lastId, { resolve, reject });
    worker.postMessage({ id: lastId, action, args });
  });
}

// --- page --------------------------------------------------------------------

let messages = []; // what the current schema defines: [{ name, sample }]
let bytes = null; // the message on show, or null while there is none
// Count the requests, so that a slow answer never overwrites a newer one.
let compiles = 0;
let encodes = 0;

function status(id, text, isError = false) {
  $(id).textContent = text;
  $(id).classList.toggle("error", isError);
}

function setMessages(list, selected) {
  messages = list;
  $("message").replaceChildren(...list.map((m, i) => new Option(m.name, i)));
  $("message").selectedIndex = Math.max(0, list.findIndex((m) => m.name === selected));
  $("message").disabled = $("sample").disabled = list.length === 0;
}

function setBytes(value) {
  bytes = value;
  $("copy").disabled = !value;
  $("dump").classList.toggle("stale", !value);
  if (value) drawDump();
}

function drawDump() {
  const table = document.createElement("table");
  for (const { offset, hex, text } of hexRows(bytes, wide.matches ? 16 : 8)) {
    const tr = table.insertRow();
    const th = document.createElement("th");
    th.scope = "row";
    th.textContent = offset;
    tr.append(th);
    const cell = tr.insertCell();
    cell.className = "hex";
    hex.forEach((h, i) => {
      if (i) cell.append(i === 8 ? "  " : " ");
      if (text[i] === "." && h !== "2e") {
        cell.append(h);
      } else {
        const b = document.createElement("b");
        b.textContent = h;
        cell.append(b);
      }
    });
    const chars = tr.insertCell();
    chars.className = "text";
    chars.textContent = text;
  }
  $("dump").replaceChildren(table);
}

const plural = (n, word) => `${n} ${word}${n === 1 ? "" : "s"}`;

async function encode() {
  const current = ++encodes;
  status("payload-status", "");
  if (!messages.length) return setBytes(null);
  try {
    const payload = parsePayload($("payload").value);
    const { bytes: encoded, ignored } = await ask("encode", { index: $("message").selectedIndex, payload });
    if (current !== encodes) return;
    setBytes(encoded);
    const json = new TextEncoder().encode(JSON.stringify(payload)).length;
    status(
      "bytes-status",
      encoded.length
        ? `${plural(encoded.length, "byte")}. The payload as compact JSON takes ${plural(json, "byte")}.`
        : "0 bytes: every field holds its default, so nothing is sent.",
    );
    if (ignored.length) status("payload-status", `Not in the schema, ignored: ${ignored.join(", ")}`);
  } catch (e) {
    if (current !== encodes) return;
    setBytes(null);
    status("bytes-status", "");
    status("payload-status", e.message, true);
  }
}

/** Compile the schema, then encode. `selected` names the message to choose. */
async function compile(selected = messages[$("message").selectedIndex]?.name) {
  const current = ++compiles;
  try {
    const list = await ask("compile", { schema: $("schema").value });
    if (current !== compiles) return;
    setMessages(list, selected);
    status("schema-status", list.length ? "Valid schema" : "Valid, but it defines no message");
    await encode();
  } catch (e) {
    if (current !== compiles) return;
    setMessages([]);
    setBytes(null);
    status("bytes-status", "");
    status("payload-status", "");
    status("schema-status", e.message, true);
  }
}

function load({ schema, payload, message }) {
  $("schema").value = schema;
  $("payload").value = payload;
  status("decode-status", "");
  return compile(message ?? "");
}

function later(fn, ms) {
  let timer;
  return () => {
    clearTimeout(timer);
    timer = setTimeout(fn, ms);
  };
}

async function copy(button, text) {
  const label = button.dataset.label ?? (button.dataset.label = button.textContent);
  try {
    await navigator.clipboard.writeText(text);
    button.textContent = "Copied";
  } catch {
    button.textContent = "Copying failed";
  }
  setTimeout(() => (button.textContent = label), 1500);
}

$("example").append(...EXAMPLES.map((e, i) => new Option(e.title, i)));
$("example").onchange = () => load(EXAMPLES[$("example").value]);
$("schema").oninput = later(() => compile(), 250);
$("payload").oninput = later(encode, 100);
$("message").onchange = () => {
  $("payload").value = printPayload(messages[$("message").selectedIndex].sample);
  encode();
};
$("sample").onclick = $("message").onchange;
$("copy").onclick = () => copy($("copy"), hexRows(bytes).map((r) => r.hex.join(" ")).join("\n"));
$("share").onclick = async () => {
  const hash = await toHash({
    schema: $("schema").value,
    payload: $("payload").value,
    message: messages[$("message").selectedIndex]?.name,
  });
  history.replaceState(null, "", hash);
  await copy($("share"), location.href);
};
$("decode").onsubmit = async (event) => {
  event.preventDefault();
  try {
    if (!messages.length) throw new Error("the schema has to be valid first");
    const value = await ask("decode", { index: $("message").selectedIndex, bytes: parseHex($("hex").value) });
    $("payload").value = printPayload(value);
    status("decode-status", "");
    await encode();
  } catch (e) {
    status("decode-status", e.message, true);
  }
};
wide.onchange = () => bytes && drawDump();

const openHash = async () => {
  const shared = await fromHash(location.hash);
  if (shared) $("example").selectedIndex = -1;
  return load(shared ?? EXAMPLES[0]);
};
addEventListener("hashchange", openHash);
setMessages([]);
setBytes(null);
openHash();
