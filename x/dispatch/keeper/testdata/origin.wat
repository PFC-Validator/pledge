;; A test contract, written by hand, that can both send a call and take its
;; reply. No contract in the repository or its dependencies does both: reflect
;; sends messages but accepts no reply from another account.
;;
;; instantiate <info>       stores <info>, the exact MessageInfo JSON of the
;;                          only sender that may call on_reply
;; {"send":<CosmosMsg>}     sends the message
;; {"jam":{}} {"unjam":{}}  make on_reply fail, or work again
;; {"on_reply":{...}}       stores the reply under "reply" and adds one to the
;;                          byte under "count", which starts at "0"
;;
;; Build: wat2wasm origin.wat -o origin.wasm (wabt)
(module
  (import "env" "db_read" (func $db_read (param i32) (result i32)))
  (import "env" "db_write" (func $db_write (param i32 i32)))
  (memory (export "memory") 2)
  (global $next (mut i32) (i32.const 2048))

  (data (i32.const 100) "{\"ok\":{\"messages\":[{\"id\":0,\"msg\":")
  (data (i32.const 200) ",\"gas_limit\":null,\"reply_on\":\"never\"}],\"attributes\":[],\"events\":[],\"data\":null}}")
  (data (i32.const 300) "{\"ok\":{\"messages\":[],\"attributes\":[],\"events\":[],\"data\":null}}")
  (data (i32.const 400) "{\"error\":\"not the dispatcher\"}")
  (data (i32.const 440) "{\"error\":\"jammed\"}")
  (data (i32.const 470) "{\"error\":\"unknown message\"}")
  (data (i32.const 500) "{\"send\":")
  (data (i32.const 510) "{\"jam\":")
  (data (i32.const 520) "{\"unjam\":")
  (data (i32.const 530) "{\"on_reply\":")
  (data (i32.const 550) "peer")
  (data (i32.const 560) "jam")
  (data (i32.const 570) "reply")
  (data (i32.const 580) "count")
  (data (i32.const 590) "01")

  (func (export "interface_version_8"))
  (func (export "deallocate") (param i32))
  (func $allocate (export "allocate") (param $size i32) (result i32)
    (local $region i32)
    (local.set $region (call $view (i32.add (global.get $next) (i32.const 12)) (local.get $size)))
    (i32.store offset=8 (local.get $region) (i32.const 0))
    (global.set $next (i32.add (global.get $next) (local.get $size)))
    (local.get $region))

  ;; view makes a region for bytes that are already in memory.
  (func $view (param $at i32) (param $size i32) (result i32)
    (local $region i32)
    (local.set $region (global.get $next))
    (i32.store (local.get $region) (local.get $at))
    (i32.store offset=4 (local.get $region) (local.get $size))
    (i32.store offset=8 (local.get $region) (local.get $size))
    (global.set $next (i32.add (local.get $region) (i32.const 12)))
    (local.get $region))
  (func $at (param $region i32) (result i32) (i32.load (local.get $region)))
  (func $len (param $region i32) (result i32) (i32.load offset=8 (local.get $region)))

  ;; starts tells whether the region begins with the bytes at $want.
  (func $starts (param $region i32) (param $want i32) (param $size i32) (result i32)
    (local $i i32)
    (if (i32.lt_u (call $len (local.get $region)) (local.get $size)) (then (return (i32.const 0))))
    (block $done
      (loop $more
        (br_if $done (i32.ge_u (local.get $i) (local.get $size)))
        (if (i32.ne
              (i32.load8_u (i32.add (call $at (local.get $region)) (local.get $i)))
              (i32.load8_u (i32.add (local.get $want) (local.get $i))))
          (then (return (i32.const 0))))
        (local.set $i (i32.add (local.get $i) (i32.const 1)))
        (br $more)))
    (i32.const 1))

  ;; append copies bytes to the end of an allocated region.
  (func $append (param $region i32) (param $from i32) (param $size i32)
    (local $i i32) (local $to i32)
    (local.set $to (i32.add (call $at (local.get $region)) (call $len (local.get $region))))
    (block $done
      (loop $more
        (br_if $done (i32.ge_u (local.get $i) (local.get $size)))
        (i32.store8 (i32.add (local.get $to) (local.get $i)) (i32.load8_u (i32.add (local.get $from) (local.get $i))))
        (local.set $i (i32.add (local.get $i) (i32.const 1)))
        (br $more)))
    (i32.store offset=8 (local.get $region) (i32.add (call $len (local.get $region)) (local.get $size))))

  (func $ok (result i32) (call $view (i32.const 300) (i32.const 62)))

  (func $send (param $msg i32) (result i32)
    (local $out i32) (local $size i32)
    (local.set $size (i32.sub (call $len (local.get $msg)) (i32.const 9)))
    (local.set $out (call $allocate (i32.add (local.get $size) (i32.const 200))))
    (call $append (local.get $out) (i32.const 100) (i32.const 33))
    (call $append (local.get $out) (i32.add (call $at (local.get $msg)) (i32.const 8)) (local.get $size))
    (call $append (local.get $out) (i32.const 200) (i32.const 80))
    (local.get $out))

  (func $on_reply (param $info i32) (param $msg i32) (result i32)
    (local $stored i32) (local $count i32)
    (local.set $stored (call $db_read (call $view (i32.const 550) (i32.const 4))))
    (if (i32.eqz (i32.and
          (i32.eq (call $len (local.get $stored)) (call $len (local.get $info)))
          (call $starts (local.get $info) (call $at (local.get $stored)) (call $len (local.get $stored)))))
      (then (return (call $view (i32.const 400) (i32.const 30)))))
    (local.set $stored (call $db_read (call $view (i32.const 560) (i32.const 3))))
    (if (local.get $stored)
      (then (if (i32.eq (i32.load8_u (call $at (local.get $stored))) (i32.const 49))
        (then (return (call $view (i32.const 440) (i32.const 18)))))))
    (call $db_write (call $view (i32.const 570) (i32.const 5)) (local.get $msg))
    (local.set $count (call $allocate (i32.const 1)))
    (local.set $stored (call $db_read (call $view (i32.const 580) (i32.const 5))))
    (i32.store8 (call $at (local.get $count)) (i32.const 49))
    (if (local.get $stored)
      (then (i32.store8 (call $at (local.get $count)) (i32.add (i32.load8_u (call $at (local.get $stored))) (i32.const 1)))))
    (i32.store offset=8 (local.get $count) (i32.const 1))
    (call $db_write (call $view (i32.const 580) (i32.const 5)) (local.get $count))
    (call $ok))

  (func (export "instantiate") (param $env i32) (param $info i32) (param $msg i32) (result i32)
    (call $db_write (call $view (i32.const 550) (i32.const 4)) (local.get $msg))
    (call $ok))

  (func (export "execute") (param $env i32) (param $info i32) (param $msg i32) (result i32)
    (if (call $starts (local.get $msg) (i32.const 500) (i32.const 8))
      (then (return (call $send (local.get $msg)))))
    (if (call $starts (local.get $msg) (i32.const 530) (i32.const 12))
      (then (return (call $on_reply (local.get $info) (local.get $msg)))))
    (if (call $starts (local.get $msg) (i32.const 510) (i32.const 7))
      (then
        (call $db_write (call $view (i32.const 560) (i32.const 3)) (call $view (i32.const 591) (i32.const 1)))
        (return (call $ok))))
    (if (call $starts (local.get $msg) (i32.const 520) (i32.const 9))
      (then
        (call $db_write (call $view (i32.const 560) (i32.const 3)) (call $view (i32.const 590) (i32.const 1)))
        (return (call $ok))))
    (call $view (i32.const 470) (i32.const 27))))
