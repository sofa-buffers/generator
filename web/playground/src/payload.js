// The JSON side of a message, driven by the schema's IR (sofabgen --dump-ir).
//
// The generated fromJSON() trusts its input: a typed array wraps a number that is
// too large, and an unknown key is skipped. Right for a program, confusing on a
// page where people type. So a payload is checked here before it gets there.

const INT_BITS = { u8: 8, u16: 16, u32: 32, u64: 64, i8: 8, i16: 16, i32: 32, i64: 64 };
const NON_FINITE = { NaN: NaN, Infinity: Infinity, "-Infinity": -Infinity };

export class PayloadError extends Error {}

/** Parse the payload text. Numbers JavaScript would round are refused. */
export function parsePayload(text) {
  let value;
  try {
    value = JSON.parse(text, (_key, v, context) => {
      if (typeof v === "number" && !Number.isSafeInteger(v) && /^-?\d+$/.test(context?.source ?? "")) {
        throw new PayloadError(`${context.source} is too large for a JSON number here: write it as "${context.source}"`);
      }
      return v;
    });
  } catch (e) {
    throw e instanceof PayloadError ? e : new PayloadError(`not valid JSON: ${e.message}`);
  }
  return value;
}

/** Print a toJSON() result. NaN and the infinities have no JSON form, so they are strings. */
export function printPayload(value) {
  const text = JSON.stringify(
    value,
    (_key, v) => (typeof v === "number" && !Number.isFinite(v) ? String(v) : v),
    2,
  );
  // Lists of plain numbers read better on one line.
  return text.replace(/\[[\s\d.,eE+-]*\]/g, (m) => m.replace(/\s+/g, " ").replace("[ ", "[").replace(" ]", "]"));
}

function namedTypes(ir) {
  return new Map((ir.named ?? []).map((n) => [n.key, n]));
}

/** The element of an array field, described the way a field is. */
function element(f) {
  const nested = f.elem_items ?? {};
  return { kind: f.elem, ref: f.elem_ref, maxlen: f.elem_maxlen, ...nested, ...(f.elem === "array" ? { kind: "array" } : {}) };
}

/**
 * Check `value` against a message of the schema.
 * @returns {{value: object, ignored: string[]}} the value for fromJSON(), and the
 *   paths of keys the schema does not know
 */
export function checkPayload(ir, message, value) {
  const named = namedTypes(ir);
  const ignored = [];

  const fail = (path, want) => {
    throw new PayloadError(`${path || "payload"}: expected ${want}`);
  };

  function object(fields, v, path, union) {
    if (v === null || typeof v !== "object" || Array.isArray(v)) fail(path, "an object");
    const known = new Map(fields.map((f) => [f.name, f]));
    const out = {};
    for (const [key, item] of Object.entries(v)) {
      const at = path ? `${path}.${key}` : key;
      const f = known.get(key);
      if (f) out[key] = field(f, item, at);
      else ignored.push(at);
    }
    if (union && Object.keys(out).length > 1) fail(path, "only one option of the union");
    return out;
  }

  function integer(kind, v, path) {
    let n;
    try {
      if (typeof v !== "number" && typeof v !== "string") throw 0;
      if (v === "") throw 0;
      n = BigInt(v);
    } catch {
      fail(path, `an integer (${kind})`);
    }
    const bits = BigInt(INT_BITS[kind]);
    const signed = kind[0] === "i";
    const min = signed ? -(1n << (bits - 1n)) : 0n;
    const max = (1n << (signed ? bits - 1n : bits)) - 1n;
    if (n < min || n > max) fail(path, `a value from ${min} to ${max} (${kind})`);
    return bits === 64n ? n.toString() : Number(n);
  }

  function field(f, v, path) {
    switch (f.kind) {
      case "boolean":
        return typeof v === "boolean" ? v : fail(path, "true or false");
      case "string":
        return typeof v === "string" ? v : fail(path, "a string");
      case "fp32":
      case "fp64":
        if (typeof v === "number") return v;
        return Object.hasOwn(NON_FINITE, v) ? NON_FINITE[v] : fail(path, `a number (${f.kind})`);
      case "blob":
        if (!Array.isArray(v)) fail(path, "an array of bytes, such as [222, 173]");
        return v.map((b, i) => integer("u8", b, `${path}[${i}]`));
      case "enum": {
        const consts = named.get(f.ref)?.consts ?? [];
        if (Number.isInteger(v)) return v;
        const hit = consts.find((c) => c.name === v);
        return hit ? hit.value : fail(path, `an integer or one of ${consts.map((c) => c.name).join(", ")}`);
      }
      case "bitfield":
        if (Number.isSafeInteger(v) && v >= 0) return v;
        return /^\d+$/.test(v) ? v : fail(path, "the flags as one non-negative integer");
      case "struct":
      case "union":
        return object(named.get(f.ref)?.fields ?? [], v, path, f.kind === "union");
      case "array":
        if (!Array.isArray(v)) fail(path, "an array");
        return v.map((item, i) => field(element(f), item, `${path}[${i}]`));
      default:
        return integer(f.kind, v, path);
    }
  }

  return { value: object(message.fields ?? [], value, "", false), ignored };
}

/** A payload with something in every field, for a schema that has none yet. */
export function samplePayload(ir, message) {
  const named = namedTypes(ir);

  function sample(f, depth) {
    switch (f.kind) {
      case "boolean":
        return true;
      case "string":
        return "hello".slice(0, f.maxlen ?? 5);
      case "fp32":
      case "fp64":
        return 1.5;
      case "blob":
        return [222, 173, 190, 239].slice(0, f.maxlen ?? 4);
      case "enum": {
        const consts = named.get(f.ref)?.consts ?? [];
        return (consts[1] ?? consts[0])?.value ?? 0;
      }
      case "bitfield": {
        const flag = named.get(f.ref)?.flags?.[0];
        const bits = flag ? 1n << BigInt(flag.pos) : 0n;
        return bits <= BigInt(Number.MAX_SAFE_INTEGER) ? Number(bits) : bits.toString();
      }
      case "struct":
        return Object.fromEntries((named.get(f.ref)?.fields ?? []).map((x) => [x.name, sample(x, depth + 1)]));
      case "union": {
        const option = named.get(f.ref)?.fields?.[0];
        return option ? { [option.name]: sample(option, depth + 1) } : {};
      }
      case "array": {
        // A type may contain an array of itself, so the nesting has to end somewhere.
        const n = depth > 3 ? 0 : Math.min(f.count ?? 2, 2);
        return Array.from({ length: n }, () => sample(element(f), depth + 1));
      }
      case "u64":
      case "i64":
        return "5000000000";
      default:
        return f.kind[0] === "i" ? -42 : 42;
    }
  }

  return Object.fromEntries((message.fields ?? []).map((f) => [f.name, sample(f, 0)]));
}
