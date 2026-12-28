/** The bytes as rows of { offset, hex: string[], text }, 16 (or `width`) per row. */
export function hexRows(bytes, width = 16) {
  const rows = [];
  for (let i = 0; i < bytes.length; i += width) {
    const row = [...bytes.subarray(i, i + width)];
    rows.push({
      offset: i.toString(16).padStart(4, "0"),
      hex: row.map((b) => b.toString(16).padStart(2, "0")),
      text: row.map((b) => (b > 0x1f && b < 0x7f ? String.fromCharCode(b) : ".")).join(""),
    });
  }
  return rows;
}

/** Bytes from hex digits. Spaces, commas, line breaks and 0x prefixes are allowed. */
export function parseHex(text) {
  const digits = text.replace(/0x/gi, "").replace(/[\s,:]+/g, "");
  const bad = digits.match(/[^0-9a-f]/i);
  if (bad) throw new Error(`"${bad[0]}" is not a hex digit`);
  if (digits.length % 2) throw new Error("the last byte has only one hex digit");
  return Uint8Array.from(digits.match(/../g) ?? [], (d) => parseInt(d, 16));
}
