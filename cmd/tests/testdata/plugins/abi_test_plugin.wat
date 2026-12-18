;; Minimal plugin exercising the documented host ABI (see PluginGuide.md).
;; Rebuild with: wat2wasm abi_test_plugin.wat -o abi_test_plugin.wasm
(module
  (import "env" "log" (func $log (param i32 i32)))
  (import "env" "kv_get" (func $kv_get (param i32 i32) (result i64)))
  (import "env" "kv_set" (func $kv_set (param i32 i32 i32 i32)))
  (import "env" "register_route" (func $register_route (param i32 i32 i32 i32 i32 i32)))

  (memory (export "memory") 1)
  (global $heap (mut i32) (i32.const 1024))

  (data (i32.const 0) "POST")
  (data (i32.const 8) "/echo")
  (data (i32.const 16) "handle_echo")
  (data (i32.const 32) "GET")
  (data (i32.const 40) "/kv")
  (data (i32.const 48) "handle_kv")
  (data (i32.const 64) "greeting")
  (data (i32.const 80) "hello from kv")
  (data (i32.const 96) "abi test plugin loaded")

  ;; Bump allocator: enough for a test, never reuses memory.
  (func (export "alloc") (param $n i32) (result i32)
    (local $p i32)
    (local.set $p (global.get $heap))
    (global.set $heap (i32.add (global.get $heap) (local.get $n)))
    (local.get $p))
  (func (export "free") (param i32 i32))

  (func (export "on_load")
    (call $log (i32.const 96) (i32.const 22))
    (call $register_route (i32.const 0) (i32.const 4) (i32.const 8) (i32.const 5) (i32.const 16) (i32.const 11))
    (call $register_route (i32.const 32) (i32.const 3) (i32.const 40) (i32.const 3) (i32.const 48) (i32.const 9))
    (call $kv_set (i32.const 64) (i32.const 8) (i32.const 80) (i32.const 13)))

  ;; Echo the request body back: (ptr << 32) | len.
  (func (export "handle_echo") (param $ptr i32) (param $len i32) (result i64)
    (i64.or
      (i64.shl (i64.extend_i32_u (local.get $ptr)) (i64.const 32))
      (i64.extend_i32_u (local.get $len))))

  ;; Return the KV value, already packed by kv_get.
  (func (export "handle_kv") (param i32 i32) (result i64)
    (call $kv_get (i32.const 64) (i32.const 8))))
