# Developing a Scutum Plugin

Plugins are WebAssembly (`.wasm`) modules that run inside Scutum's [wazero](https://wazero.io) sandbox. A plugin can add HTTP routes to the API, keep small key/value state, make outbound HTTP requests and write to the Scutum log. It can do nothing else: there is no filesystem, network, or process access beyond the host functions listed below.

Any toolchain that produces a WASM module with the right imports and exports works. This guide has complete, tested examples for **Rust**, **TinyGo** and **AssemblyScript**.

- [1. How plugins run](#1-how-plugins-run)
- [2. ABI reference](#2-abi-reference)
- [3. Example: Rust](#3-example-rust)
- [4. Example: TinyGo](#4-example-tinygo)
- [5. Example: AssemblyScript](#5-example-assemblyscript)
- [6. Installing and calling a plugin](#6-installing-and-calling-a-plugin)

---

## 1. How plugins run

- **Loading.** When a plugin is uploaded, and again on every startup until it is unloaded, Scutum compiles it and creates one instance. If the module exports `_initialize` (a WASI "reactor", e.g. TinyGo) or `_start`, it runs first. Then the plugin's `on_load` export is called once. This is where routes are registered.
- **Routes.** A route registered as `GET /hello` by the plugin named `hello` is served at `/api/plugin/hello/hello`.
- **Authentication.** Plugin routes are never public. Callers need a valid session token or API key, and the `plugins:read` permission for `GET`/`HEAD` routes or `plugins:write` for any other method.
- **Instances.** Each request runs on a module instance from a pool, and Scutum creates more instances when requests run concurrently. `on_load` runs on the first instance only. **Don't keep state in global variables**: other instances won't see it, and an instance can be replaced at any time. Use the KV store instead.
- **Unloading.** `on_unload` is called (if exported) before the plugin is removed, and it is no longer loaded on startup. Its routes answer `503` until a plugin with the same name is loaded again.
- **Limits.** Each instance can use at most **2 MiB of memory** (32 WASM pages). Outbound HTTP requests time out after 10 seconds.

---

## 2. ABI reference

All pointers and lengths are `i32` offsets into the plugin's exported `memory`.

### Packed values

Functions that hand a byte buffer across the boundary use a single `i64`:

```
packed = (ptr << 32) | len        0 means "nothing"
```

### Host functions (imported from module `env`)

| Import | WASM signature | Description |
|---|---|---|
| `log` | `(ptr i32, len i32)` | Writes a UTF-8 message to the Scutum log, prefixed with the plugin name. |
| `register_route` | `(method_ptr, method_len, path_ptr, path_len, handler_ptr, handler_len: i32)` | Registers `METHOD /path`, handled by the export named `handler`. Call it from `on_load`. Use fixed paths: handlers only receive the request body. |
| `kv_get` | `(key_ptr i32, key_len i32) -> i64` | Returns the value as a packed buffer the plugin owns (free it), or `0` if the key is missing or empty. |
| `kv_set` | `(key_ptr, key_len, val_ptr, val_len: i32)` | Stores a value. |
| `http_request` | `(method_ptr, method_len, url_ptr, url_len: i32) -> i64` | Sends a request without a body and returns the response body as a packed buffer the plugin owns, or `0` on failure. |

The KV store is **shared by all plugins** (prefix your keys, e.g. `myplugin/…`) and **persistent**: values are stored, encrypted, in Scutum's database and survive restarts and upgrades.

### Plugin exports

| Export | Signature | Required | Description |
|---|---|---|---|
| `memory` | memory | yes | The plugin's linear memory. All three toolchains export it by default. |
| `alloc` | `(size i32) -> i32` | yes* | Returns a buffer of `size` bytes the host writes into: request bodies, `kv_get` values and `http_request` responses. |
| `free` | `(ptr i32, size i32)` | recommended | Releases a buffer from `alloc`. The host calls it for request bodies and response bodies it has finished with. |
| `on_load` | `()` | no | Called once after loading. Register routes here. |
| `on_unload` | `()` | no | Called before unloading. |
| *route handlers* | `(body_ptr i32, body_len i32) -> i64` | | One export per route, named in `register_route`. |

\* Needed by any plugin that receives a request body or calls `kv_get`/`http_request`.

### Route handlers

- The handler receives the request body (`0, 0` if there is none). The host frees it after the handler returns, so **copy anything you want to keep**.
- It returns the response body as a packed buffer allocated with its own `alloc`; the host copies it and then calls `free`. Return `0` for an empty body.
- The response status is `200`. If the handler traps, the caller gets `500`.

### Memory ownership summary

| Buffer | Allocated by | Freed by |
|---|---|---|
| Request body passed to a handler | host, via `alloc` | host, via `free` |
| Response body returned by a handler | plugin | host, via `free` |
| `kv_get` / `http_request` result | host, via `alloc` | plugin |
| Strings the plugin passes to host functions | plugin | plugin (the host copies them during the call) |

---

## 3. Example: Rust

A plugin with `GET /hello` and `POST /count` (a counter kept in the KV store).

**`Cargo.toml`**

```toml
[package]
name = "hello-plugin"
version = "0.1.0"
edition = "2021"

[lib]
crate-type = ["cdylib"]

[profile.release]
opt-level = "s"
lto = true
```

**`src/lib.rs`**

```rust
use std::alloc::{alloc as heap_alloc, dealloc, Layout};

// ── Host functions ───────────────────────────────────────────────────────────
#[link(wasm_import_module = "env")]
extern "C" {
    fn log(ptr: *const u8, len: usize);
    fn kv_get(key_ptr: *const u8, key_len: usize) -> u64;
    fn kv_set(key_ptr: *const u8, key_len: usize, val_ptr: *const u8, val_len: usize);
    fn register_route(
        method_ptr: *const u8, method_len: usize,
        path_ptr: *const u8, path_len: usize,
        handler_ptr: *const u8, handler_len: usize,
    );
}

// ── Memory exports the host uses ─────────────────────────────────────────────
#[no_mangle]
pub extern "C" fn alloc(size: usize) -> *mut u8 {
    if size == 0 {
        return std::ptr::null_mut();
    }
    unsafe { heap_alloc(Layout::from_size_align(size, 1).unwrap()) }
}

#[no_mangle]
pub extern "C" fn free(ptr: *mut u8, size: usize) {
    if !ptr.is_null() && size > 0 {
        unsafe { dealloc(ptr, Layout::from_size_align(size, 1).unwrap()) }
    }
}

// ── Helpers ──────────────────────────────────────────────────────────────────
fn host_log(msg: &str) {
    unsafe { log(msg.as_ptr(), msg.len()) }
}

/// Takes ownership of a (ptr << 32) | len value the host allocated with `alloc`.
fn take_packed(packed: u64) -> Option<Vec<u8>> {
    if packed == 0 {
        return None;
    }
    let (ptr, len) = ((packed >> 32) as usize as *mut u8, packed as u32 as usize);
    Some(unsafe { Vec::from_raw_parts(ptr, len, len) })
}

/// Hands a response body to the host, which copies it and calls `free`.
fn respond(body: &[u8]) -> u64 {
    if body.is_empty() {
        return 0;
    }
    let ptr = Box::into_raw(body.to_vec().into_boxed_slice()) as *mut u8;
    ((ptr as u64) << 32) | body.len() as u64
}

// ── Lifecycle ────────────────────────────────────────────────────────────────
#[no_mangle]
pub extern "C" fn on_load() {
    for (method, path, handler) in [("GET", "/hello", "handle_hello"), ("POST", "/count", "handle_count")] {
        unsafe {
            register_route(
                method.as_ptr(), method.len(),
                path.as_ptr(), path.len(),
                handler.as_ptr(), handler.len(),
            )
        }
    }
    host_log("hello-plugin loaded");
}

// ── Route handlers: (request body ptr, len) -> packed response ───────────────
#[no_mangle]
pub extern "C" fn handle_hello(_req_ptr: *const u8, _req_len: usize) -> u64 {
    respond(b"hello from rust")
}

#[no_mangle]
pub extern "C" fn handle_count(_req_ptr: *const u8, _req_len: usize) -> u64 {
    let key = "hello-plugin/count";
    let current = take_packed(unsafe { kv_get(key.as_ptr(), key.len()) })
        .and_then(|v| String::from_utf8(v).ok())
        .and_then(|s| s.parse::<u64>().ok())
        .unwrap_or(0);
    let next = (current + 1).to_string();
    unsafe { kv_set(key.as_ptr(), key.len(), next.as_ptr(), next.len()) }
    respond(next.as_bytes())
}
```

**Build**

```sh
rustup target add wasm32-unknown-unknown
cargo build --release --target wasm32-unknown-unknown
# → target/wasm32-unknown-unknown/release/hello_plugin.wasm
```

Rust reserves a 1 MiB stack by default, which leaves about 1 MiB for the heap. If you need more, shrink the stack, e.g. `RUSTFLAGS="-C link-arg=-zstack-size=65536"`.

---

## 4. Example: TinyGo

The same plugin in Go, built with [TinyGo](https://tinygo.org) and its `wasm-unknown` target (tested with TinyGo 0.45).

**`go.mod`**

```
module hello-plugin

go 1.22
```

**`main.go`**

```go
package main

import (
	"strconv"
	"unsafe"
)

// ── Host functions ───────────────────────────────────────────────────────────

//go:wasmimport env log
func hostLog(ptr, size uint32)

//go:wasmimport env kv_get
func kvGet(keyPtr, keyLen uint32) uint64

//go:wasmimport env kv_set
func kvSet(keyPtr, keyLen, valPtr, valLen uint32)

//go:wasmimport env register_route
func registerRoute(methodPtr, methodLen, pathPtr, pathLen, handlerPtr, handlerLen uint32)

// ── Memory exports the host uses ─────────────────────────────────────────────

// live keeps buffers handed to the host reachable until it frees them, so
// the garbage collector doesn't reclaim them.
var live = map[uint32][]byte{}

//export alloc
func alloc(size uint32) uint32 {
	if size == 0 {
		return 0
	}
	buf := make([]byte, size)
	ptr := uint32(uintptr(unsafe.Pointer(&buf[0])))
	live[ptr] = buf
	return ptr
}

//export free
func free(ptr, size uint32) {
	delete(live, ptr)
}

// ── Helpers ──────────────────────────────────────────────────────────────────

// strPtr returns a pointer/length pair for s. Valid while s is in use.
func strPtr(s string) (uint32, uint32) {
	if len(s) == 0 {
		return 0, 0
	}
	return uint32(uintptr(unsafe.Pointer(unsafe.StringData(s)))), uint32(len(s))
}

func log(msg string) {
	p, n := strPtr(msg)
	hostLog(p, n)
}

// takeString copies a (ptr << 32) | len value from the host and frees it.
func takeString(packed uint64) (string, bool) {
	if packed == 0 {
		return "", false
	}
	ptr, n := uint32(packed>>32), uint32(packed)
	s := string(unsafe.Slice((*byte)(unsafe.Pointer(uintptr(ptr))), n))
	free(ptr, n)
	return s, true
}

// respond hands a response body to the host, which copies it and calls free.
func respond(body string) uint64 {
	if body == "" {
		return 0
	}
	ptr := alloc(uint32(len(body)))
	copy(live[ptr], body)
	return uint64(ptr)<<32 | uint64(len(body))
}

func route(method, path, handler string) {
	mp, ml := strPtr(method)
	pp, pl := strPtr(path)
	hp, hl := strPtr(handler)
	registerRoute(mp, ml, pp, pl, hp, hl)
}

// ── Lifecycle ────────────────────────────────────────────────────────────────

//export on_load
func onLoad() {
	route("GET", "/hello", "handle_hello")
	route("POST", "/count", "handle_count")
	log("hello-plugin loaded")
}

// ── Route handlers: (request body ptr, len) -> packed response ───────────────

//export handle_hello
func handleHello(reqPtr, reqLen uint32) uint64 {
	return respond("hello from tinygo")
}

//export handle_count
func handleCount(reqPtr, reqLen uint32) uint64 {
	key := "hello-plugin/count"
	kp, kl := strPtr(key)
	n := 0
	if v, ok := takeString(kvGet(kp, kl)); ok {
		n, _ = strconv.Atoi(v)
	}
	next := strconv.Itoa(n + 1)
	vp, vl := strPtr(next)
	kvSet(kp, kl, vp, vl)
	return respond(next)
}

func main() {}
```

**Build**

```sh
tinygo build -o hello_plugin.wasm -target=wasm-unknown -opt=s -no-debug .
```

The `live` map is how TinyGo plugins hand memory to the host: a buffer from `alloc` must stay reachable until the host frees it, or the garbage collector could reuse it.

---

## 5. Example: AssemblyScript

The same plugin in [AssemblyScript](https://www.assemblyscript.org).

**`assembly/index.ts`**

```ts
// ── Host functions ───────────────────────────────────────────────────────────
@external("env", "log")
declare function host_log(ptr: usize, len: usize): void;
@external("env", "kv_get")
declare function kv_get(keyPtr: usize, keyLen: usize): u64;
@external("env", "kv_set")
declare function kv_set(keyPtr: usize, keyLen: usize, valPtr: usize, valLen: usize): void;
@external("env", "register_route")
declare function register_route(
  methodPtr: usize, methodLen: usize,
  pathPtr: usize, pathLen: usize,
  handlerPtr: usize, handlerLen: usize,
): void;

// ── Memory exports the host uses (unmanaged heap, outside the GC) ────────────
export function alloc(size: usize): usize {
  return size == 0 ? 0 : heap.alloc(size);
}

export function free(ptr: usize, size: usize): void {
  if (ptr != 0) heap.free(ptr);
}

// ── Helpers ──────────────────────────────────────────────────────────────────
function utf8(s: string): ArrayBuffer {
  return String.UTF8.encode(s);
}

function log(msg: string): void {
  const b = utf8(msg);
  host_log(changetype<usize>(b), b.byteLength);
}

// Copies a (ptr << 32) | len value from the host into a string and frees it.
function takeString(packed: u64): string | null {
  if (packed == 0) return null;
  const ptr = <usize>(packed >> 32);
  const len = <usize>(packed & 0xffffffff);
  const s = String.UTF8.decodeUnsafe(ptr, len);
  heap.free(ptr);
  return s;
}

// Hands a response body to the host, which copies it and calls `free`.
function respond(body: string): u64 {
  const b = utf8(body);
  const len = <usize>b.byteLength;
  if (len == 0) return 0;
  const ptr = heap.alloc(len);
  memory.copy(ptr, changetype<usize>(b), len);
  return (<u64>ptr << 32) | <u64>len;
}

function route(method: string, path: string, handler: string): void {
  const m = utf8(method), p = utf8(path), h = utf8(handler);
  register_route(
    changetype<usize>(m), m.byteLength,
    changetype<usize>(p), p.byteLength,
    changetype<usize>(h), h.byteLength,
  );
}

// ── Lifecycle ────────────────────────────────────────────────────────────────
export function on_load(): void {
  route("GET", "/hello", "handle_hello");
  route("POST", "/count", "handle_count");
  log("hello-plugin loaded");
}

// ── Route handlers: (request body ptr, len) -> packed response ───────────────
export function handle_hello(reqPtr: usize, reqLen: usize): u64 {
  return respond("hello from assemblyscript");
}

export function handle_count(reqPtr: usize, reqLen: usize): u64 {
  const key = utf8("hello-plugin/count");
  const current = takeString(kv_get(changetype<usize>(key), key.byteLength));
  let next: i64 = 1;
  if (current !== null) next += I64.parseInt(current);
  const v = utf8(next.toString());
  kv_set(changetype<usize>(key), key.byteLength, changetype<usize>(v), v.byteLength);
  return respond(next.toString());
}
```

**Build**

```sh
npm install --save-dev assemblyscript
npx asc assembly/index.ts -o hello_plugin.wasm --optimize --use abort=
```

`--use abort=` is required: by default AssemblyScript imports an `env.abort` function, which Scutum doesn't provide, so the module would fail to load. With it, an abort traps instead (and the request gets `500`).

Buffers shared with the host use `heap.alloc`/`heap.free`, which sit outside AssemblyScript's garbage collector.

---

## 6. Installing and calling a plugin

Upload the `.wasm` file in the UI (**Plugins**), or with the API. Uploading needs the `plugins:admin` permission. The name (letters, digits, `-` and `_`, up to 64 characters) becomes part of the plugin's URL:

```sh
curl -X POST https://<hub>/api/plugins/upload \
  -H "Authorization: Bearer <token>" \
  -F name=hello \
  -F file=@hello_plugin.wasm
```

Then call its routes:

```sh
curl -H "Authorization: Bearer <token>" https://<hub>/api/plugin/hello/hello
# hello from rust

curl -X POST -H "Authorization: Bearer <token>" https://<hub>/api/plugin/hello/count
# 1
```

The file is stored as `$PLUGINS_DIR/<name>.wasm`. To ship a new version, unload the plugin (`DELETE /api/plugins/hello`) and upload the new file under the same name; uploading a name that is already loaded is rejected with `409`.

A minimal plugin written directly in WebAssembly text format, used by Scutum's own tests, is in [`cmd/tests/testdata/plugins/abi_test_plugin.wat`](cmd/tests/testdata/plugins/abi_test_plugin.wat).
