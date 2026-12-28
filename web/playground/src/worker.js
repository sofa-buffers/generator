// Runs the generator and the generated code away from the page: a large schema
// never blocks typing, and code from a shared link has no access to the document.

import { compile } from "./engine.js";

async function start() {
  // wasm_exec.js is a classic script that defines globalThis.Go.
  await import(new URL("./wasm_exec.js", import.meta.url).href);
  const response = await fetch(new URL("./sofabgen.wasm.gz", import.meta.url));
  if (!response.ok) throw new Error(`loading the generator failed: HTTP ${response.status}`);
  let wasm = await response.arrayBuffer();
  // Some servers mark a .gz file as compressed, and the browser then unpacks it.
  const head = new Uint8Array(wasm, 0, 2);
  if (head[0] === 0x1f && head[1] === 0x8b) {
    wasm = await new Response(new Blob([wasm]).stream().pipeThrough(new DecompressionStream("gzip"))).arrayBuffer();
  }
  const go = new globalThis.Go();
  const { instance } = await WebAssembly.instantiate(wasm, go.importObject);
  go.run(instance);
}

const ready = start();
let messages = [];

const actions = {
  compile({ schema }) {
    messages = [];
    messages = compile(globalThis.sofabgenGenerate, schema);
    return messages.map((m) => ({ name: m.name, sample: m.sample() }));
  },
  encode: ({ index, payload }) => messages[index].encode(payload),
  decode: ({ index, bytes }) => messages[index].decode(bytes),
};

self.onmessage = async ({ data: { id, action, args } }) => {
  try {
    await ready;
    self.postMessage({ id, result: actions[action](args) });
  } catch (e) {
    self.postMessage({ id, error: e?.message ?? String(e) });
  }
};
