# SofaBuffers playground

A web page with three columns: a schema, a payload as JSON, and the message that
payload encodes to, as a hex dump. It also decodes: paste a message as hex and the
payload column shows its values.

Everything runs in the browser. There is no server, and neither the schema nor the
payload leaves the page. **Copy link** puts both into the part of the address after
`#`, which browsers do not send either.

## Run it

Needs Go (the version in `go.mod`) and Node 22 or newer.

```sh
cd web/playground
npm ci
npm run build    # writes dist/, static files for any web server
npm run serve    # http://localhost:8080, or PORT=… npm run serve
npm test         # needs a build
```

## How it works

1. `cmd/playground` is the generator with only its TypeScript backend, compiled to
   WebAssembly. It turns the schema text into the module `sofabgen --lang typescript`
   writes.
2. [sucrase](https://github.com/alangpierce/sucrase) turns that module into JavaScript.
3. The page runs it with the published `@sofa-buffers/corelib` and calls the generated
   `fromJSON()`, `encode()`, `decode()` and `toJSON()`.

Steps 1 to 3 run in a web worker (`src/worker.js`), so typing never waits for them.

## Payload format

| Schema type | JSON |
|---|---|
| `u64`, `i64` | a string (`"18446744073709551615"`), or a number where JavaScript can hold it exactly |
| `fp32`, `fp64` | a number, or `"NaN"`, `"Infinity"`, `"-Infinity"` |
| `blob` | an array of bytes: `[222, 173]` |
| `enum` | the value or the name: `3` or `"DRIVE"` |
| `bitfield` | all flags as one integer |
| `union` | an object with the one option that is set |

## Limits

- One schema file: a `$ref` into another file is refused.
- The generator runs with its default options.
