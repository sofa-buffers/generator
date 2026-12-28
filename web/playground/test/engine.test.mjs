// The whole chain without a browser: needs a build (npm run build).
import assert from "node:assert/strict";
import { readdirSync, readFileSync } from "node:fs";
import { test } from "node:test";
import { gunzipSync } from "node:zlib";
import { compile } from "../src/engine.js";
import { hexRows, parseHex } from "../src/hex.js";
import { checkPayload, parsePayload, printPayload } from "../src/payload.js";
import { fromHash, toHash } from "../src/share.js";

const file = (path) => new URL(`../${path}`, import.meta.url);
const read = (path) => readFileSync(file(path), "utf8");

await import(file("dist/wasm_exec.js").href);
const go = new globalThis.Go();
const { instance } = await WebAssembly.instantiate(gunzipSync(readFileSync(file("dist/sofabgen.wasm.gz"))), go.importObject);
go.run(instance);
const build = (schema) => compile(globalThis.sofabgenGenerate, schema);
const hex = (bytes) => Buffer.from(bytes).toString("hex");

const examples = readdirSync(file("examples")).filter((f) => f.endsWith(".yaml"));

for (const name of examples) {
  test(`example ${name}: its payload and the sample values survive the round trip`, () => {
    const messages = build(read(`examples/${name}`));
    const own = parsePayload(read(`examples/${name.replace(".yaml", ".json")}`));
    const described = messages.find((m) => m.name === "vehicle") ?? messages[0];
    messages.forEach((m) => {
      for (const payload of m === described ? [own, m.sample()] : [m.sample()]) {
        const { bytes, ignored } = m.encode(payload);
        assert.deepEqual(ignored, []);
        const again = parsePayload(printPayload(m.decode(bytes)));
        assert.equal(hex(m.encode(again).bytes), hex(bytes));
        assert.deepEqual(again, payload);
      }
    });
  });
}

test("the bytes are the ones the format asks for", () => {
  const [m] = build("version: 1\nmessages:\n  m:\n    payload:\n      a: {id: 1, type: u32}\n      b: {id: 2, type: string}\n");
  assert.equal(hex(m.encode({ a: 300, b: "hi" }).bytes), "08ac0212126869");
  assert.deepEqual(m.decode(parseHex("08 ac 02, 0x12 12 68 69")), { a: 300, b: "hi" });
  assert.equal(m.encode({}).bytes.length, 0);
});

test("the example schema with every type compiles and its sample values encode", () => {
  const [m] = build(readFileSync(new URL("../../../examples/messages/example.yaml", import.meta.url), "utf8"));
  const { bytes, ignored } = m.encode(m.sample());
  assert.ok(bytes.length > 0);
  assert.deepEqual(ignored, []);
  assert.equal(hex(m.encode(parsePayload(printPayload(m.decode(bytes)))).bytes), hex(bytes));
});

test("schema errors name the place", () => {
  assert.throws(() => build("version: 1\nmessages:\n  m:\n    payload:\n      a: {id: 0, type: u33}\n"), /u33/);
  assert.throws(() => build("a: ["), /schema/);
});

const ir = {
  messages: [{ name: "m", fields: [
    { name: "n", kind: "u8" }, { name: "big", kind: "i64" }, { name: "f", kind: "fp64" }, { name: "s", kind: "string" },
    { name: "b", kind: "blob" }, { name: "e", kind: "enum", ref: "E" }, { name: "u", kind: "union", ref: "U" },
    { name: "l", kind: "array", elem: "array", elem_items: { elem: "u16" } }, { name: "ok", kind: "boolean" },
  ] }],
  named: [
    { key: "E", consts: [{ name: "ON", value: 7 }] },
    { key: "U", fields: [{ name: "x", kind: "u8" }, { name: "y", kind: "u8" }] },
  ],
};
const check = (v) => checkPayload(ir, ir.messages[0], v);

test("a payload that does not fit is refused, with the field named", () => {
  for (const [value, message] of [
    [{ n: 256 }, /^n: .*0 to 255/], [{ n: -1 }, /^n:/], [{ n: 1.5 }, /^n: expected an integer/], [{ n: null }, /^n:/],
    [{ n: "" }, /^n:/], [{ big: "9223372036854775808" }, /^big:/], [{ f: "x" }, /^f:/], [{ s: 1 }, /^s:/],
    [{ b: [256] }, /^b\[0\]:/], [{ b: "ff" }, /^b:/], [{ e: "OFF" }, /^e: .*ON/], [{ u: { x: 1, y: 2 } }, /^u: .*one option/],
    [{ l: [[1], [2, 70000]] }, /^l\[1\]\[1\]:/], [{ l: [1] }, /^l\[0\]: expected an array/], [{ ok: 1 }, /^ok:/],
    [[], /^payload:/], [null, /^payload:/], ["x", /^payload:/],
  ]) assert.throws(() => check(value), { message }, JSON.stringify(value));
});

test("accepted spellings", () => {
  const { value, ignored } = check({ n: 255, big: "-9223372036854775808", f: "-Infinity", e: "ON", u: { y: 3, z: 1 }, extra: 1 });
  assert.deepEqual(value, { n: 255, big: "-9223372036854775808", f: -Infinity, e: 7, u: { y: 3 } });
  assert.deepEqual(ignored, ["u.z", "extra"]);
  assert.ok(Number.isNaN(check({ f: "NaN" }).value.f));
  assert.match(printPayload({ f: NaN, l: [1, 2] }), /"NaN"[\s\S]*\[1, 2\]/);
});

test("a number JavaScript would round is refused", () => {
  assert.throws(() => parsePayload('{"a": 18446744073709551615}'), /write it as "18446744073709551615"/);
  assert.equal(parsePayload('{"a": 1e300}').a, 1e300);
  assert.throws(() => parsePayload("{"), /not valid JSON/);
});

test("hex", () => {
  assert.deepEqual(hexRows(Uint8Array.from([0x41, 0x2e, 0x00]), 2), [
    { offset: "0000", hex: ["41", "2e"], text: "A." }, { offset: "0002", hex: ["00"], text: "." },
  ]);
  assert.throws(() => parseHex("0"), /one hex digit/);
  assert.throws(() => parseHex("zz"), /not a hex digit/);
  assert.equal(parseHex(" ").length, 0);
});

test("a link carries the state", async () => {
  const state = { schema: "version: 1 # °C\n".repeat(50), payload: "{}", message: "m" };
  const hash = await toHash(state);
  assert.match(hash, /^#[\w-]+$/);
  assert.deepEqual(await fromHash(hash), state);
  assert.equal(await fromHash("#nonsense"), null);
  assert.equal(await fromHash(""), null);
});
