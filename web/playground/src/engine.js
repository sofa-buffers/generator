// Schema text in, a runnable message class out.
//
// The generator (WebAssembly) writes a TypeScript module, sucrase turns it into
// JavaScript, and the module is run with the SofaBuffers corelib as its one import.
// The classes are the ones sofabgen writes for any TypeScript project, so what the
// page encodes is what such a project encodes.

import * as corelib from "@sofa-buffers/corelib";
import { transform } from "sucrase";
import { checkPayload, samplePayload } from "./payload.js";

const DECODER = "__Decoder";

/** @param generate the function cmd/playground installs: schema text to JSON text */
export function compile(generate, schema) {
  const { error, ir, code } = JSON.parse(generate(schema));
  if (error) throw new Error(error);

  const js = transform(code, { transforms: ["typescript", "imports"] }).code;
  const exports = {};
  new Function("require", "exports", js)((name) => {
    if (name !== "@sofa-buffers/corelib") throw new Error(`unexpected import ${name}`);
    return corelib;
  }, exports);

  // A message is an exported class that has a decoder beside it, in schema order.
  // The class name is the backend's choice, so it is read here and not derived.
  const classes = Object.keys(exports)
    .filter((name) => name.endsWith(DECODER))
    .map((name) => exports[name.slice(0, -DECODER.length)]);
  const messages = ir.messages ?? [];
  if (classes.length !== messages.length) {
    throw new Error(`generated ${classes.length} classes for ${messages.length} messages`);
  }
  return messages.map((m, i) => new Message(ir, m, classes[i]));
}

class Message {
  #ir;
  #def;
  #cls;

  constructor(ir, def, cls) {
    this.#ir = ir;
    this.#def = def;
    this.#cls = cls;
  }

  get name() {
    return this.#def.name;
  }

  sample() {
    return samplePayload(this.#ir, this.#def);
  }

  encode(payload) {
    const { value, ignored } = checkPayload(this.#ir, this.#def, payload);
    return { bytes: this.#cls.fromJSON(value).encode(), ignored };
  }

  decode(bytes) {
    return this.#cls.decode(bytes).toJSON();
  }
}
