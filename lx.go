package main

import (
	"bytes"
	"compress/flate"
	"compress/zlib"
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/md5"
	"crypto/rand"
	"crypto/rsa"
	"crypto/sha1"
	"crypto/x509"
	"encoding/hex"
	"encoding/json"
	"encoding/pem"
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/url"
	"strings"
	"sync"
	"time"

	"github.com/dop251/goja"
)

// 洛雪音源宿主（Go/goja 版），协议与主页 lib/lx-host.mjs 一致
type SourceRuntime struct {
	id         int64
	name       string
	vm         *goja.Runtime
	handler    goja.Callable
	platforms  map[string]map[string]any // wy -> {name,type,qualitys}
	gate       chan struct{}
	requestCtx context.Context
	life       context.Context
	close      context.CancelFunc
	jobs       chan func()
	initErr    error
	ready      bool
}

const jsPrelude = `
var console = { log:function(){}, info:function(){}, warn:function(){}, error:function(){}, debug:function(){},
  trace:function(){}, dir:function(){}, table:function(){}, group:function(){}, groupEnd:function(){},
  groupCollapsed:function(){}, count:function(){}, countReset:function(){}, assert:function(){},
  time:function(){}, timeEnd:function(){}, timeLog:function(){} };
function __b64encode(bytes){ var s=''; for(var i=0;i<bytes.length;i++) s+=String.fromCharCode(bytes[i]); return btoa(s); }
function __b64decode(str){ var s=atob(str); var b=new Uint8Array(s.length); for(var i=0;i<s.length;i++) b[i]=s.charCodeAt(i); return b; }
function __utf8encode(str){ return new TextEncoder().encode(str); }
function __utf8decode(bytes){ return new TextDecoder().decode(bytes); }
function __hexencode(bytes){ var s=''; for(var i=0;i<bytes.length;i++){ var h=bytes[i].toString(16); s+=(h.length<2?'0':'')+h; } return s; }
function __hexdecode(str){ var b=new Uint8Array(str.length/2); for(var i=0;i<b.length;i++) b[i]=parseInt(str.substr(i*2,2),16); return b; }
function __wrapBuf(u8){
  u8.toString = function(enc){
    enc = (enc||'utf8').toLowerCase();
    if(enc==='hex') return __hexencode(this);
    if(enc==='base64') return __b64encode(this);
    if(enc==='binary'||enc==='latin1'){ var s=''; for(var i=0;i<this.length;i++) s+=String.fromCharCode(this[i]); return s; }
    return __utf8decode(this);
  };
  return u8;
}
var Buffer = {
  from: function(v, enc){
    if(v instanceof Uint8Array) return __wrapBuf(new Uint8Array(v));
    if(Array.isArray(v)) return __wrapBuf(new Uint8Array(v));
    if(typeof v==='number') return __wrapBuf(new Uint8Array(v));
    v = String(v); enc=(enc||'utf8').toLowerCase();
    if(enc==='hex') return __wrapBuf(__hexdecode(v));
    if(enc==='base64') return __wrapBuf(__b64decode(v));
    if(enc==='binary'||enc==='latin1'){ var b=new Uint8Array(v.length); for(var i=0;i<v.length;i++) b[i]=v.charCodeAt(i)&0xff; return __wrapBuf(b); }
    return __wrapBuf(__utf8encode(v));
  },
  alloc: function(n){ return __wrapBuf(new Uint8Array(n)); },
  isBuffer: function(v){ return v instanceof Uint8Array; },
  concat: function(list){ var len=0; list.forEach(function(b){len+=b.length}); var out=new Uint8Array(len); var off=0;
    list.forEach(function(b){ out.set(b,off); off+=b.length; }); return __wrapBuf(out); },
  byteLength: function(s){ return __utf8encode(String(s)).length; }
};
if(typeof TextEncoder==='undefined'){
  var TextEncoder = function(){}; TextEncoder.prototype.encode = function(s){
    s = unescape(encodeURIComponent(String(s))); var b=new Uint8Array(s.length);
    for(var i=0;i<s.length;i++) b[i]=s.charCodeAt(i); return b; };
  var TextDecoder = function(){}; TextDecoder.prototype.decode = function(b){
    var s=''; for(var i=0;i<b.length;i++) s+=String.fromCharCode(b[i]);
    try{ return decodeURIComponent(escape(s)); }catch(e){ return s; } };
}
if(typeof atob==='undefined'){
  var __b64chars='ABCDEFGHIJKLMNOPQRSTUVWXYZabcdefghijklmnopqrstuvwxyz0123456789+/';
  var atob=function(s){ s=String(s).replace(/[^A-Za-z0-9+/=]/g,''); var out='';
    for(var i=0;i<s.length;i+=4){ var n=0,c=0;
      for(var j=0;j<4;j++){ var ch=s[i+j]; if(ch&&ch!=='='){ n=(n<<6)|__b64chars.indexOf(ch); c++; } else n<<=6; }
      for(var k=0;k<c-1;k++) out+=String.fromCharCode((n>>(16-8*k))&0xff); }
    return out; };
  var btoa=function(s){ s=String(s); var out='';
    for(var i=0;i<s.length;i+=3){ var a=s.charCodeAt(i), b=i+1<s.length?s.charCodeAt(i+1):0, c=i+2<s.length?s.charCodeAt(i+2):0;
      var n=(a<<16)|(b<<8)|c;
      out+=__b64chars[(n>>18)&63]+__b64chars[(n>>12)&63]+(i+1<s.length?__b64chars[(n>>6)&63]:'=')+(i+2<s.length?__b64chars[n&63]:'='); }
    return out; };
}
if(typeof URLSearchParams==='undefined'){
  var URLSearchParams=function(init){ this._p=[];
    if(typeof init==='string'){ var self=this; init.replace(/^\?/,'').split('&').forEach(function(kv){ if(!kv)return;
      var i=kv.indexOf('='); self._p.push([decodeURIComponent(kv.slice(0,i<0?kv.length:i).replace(/\+/g,' ')),
        i<0?'':decodeURIComponent(kv.slice(i+1).replace(/\+/g,' '))]); }); }
    else if(init&&typeof init==='object'){ for(var k in init) this._p.push([k,String(init[k])]); } };
  URLSearchParams.prototype.append=function(k,v){ this._p.push([k,String(v)]); };
  URLSearchParams.prototype.set=function(k,v){ this._p=this._p.filter(function(p){return p[0]!==k}); this._p.push([k,String(v)]); };
  URLSearchParams.prototype.get=function(k){ for(var i=0;i<this._p.length;i++) if(this._p[i][0]===k) return this._p[i][1]; return null; };
  URLSearchParams.prototype.has=function(k){ return this.get(k)!==null; };
  URLSearchParams.prototype.toString=function(){ return this._p.map(function(p){
    return encodeURIComponent(p[0])+'='+encodeURIComponent(p[1]); }).join('&'); };
}
if(typeof URL==='undefined'){
  var URL=function(u, base){
    if(base && !/^[a-z]+:/i.test(u)){ var b=new URL(base);
      if(u.indexOf('//')===0) u=b.protocol+u;
      else if(u.charAt(0)==='/') u=b.origin+u;
      else u=b.origin+b.pathname.replace(/[^/]*$/,'')+u; }
    var m=String(u).match(/^([a-z][a-z0-9+.-]*:)\/\/([^/?#]*)([^?#]*)(\?[^#]*)?(#.*)?$/i);
    if(!m) throw new Error('Invalid URL: '+u);
    this.protocol=m[1].toLowerCase(); this.host=m[2]; this.hostname=m[2].split(':')[0];
    this.port=m[2].split(':')[1]||''; this.pathname=m[3]||'/'; this.search=m[4]||''; this.hash=m[5]||'';
    this.origin=this.protocol+'//'+this.host; this.href=this.origin+this.pathname+this.search+this.hash;
    this.searchParams=new URLSearchParams(this.search);
  };
}
var globalThis = this;
var window = globalThis;
var self = globalThis;
`

var lxHTTPClient = &http.Client{
	Timeout:       20 * time.Second,
	Transport:     publicTransport(),
	CheckRedirect: publicMediaClient.CheckRedirect,
}

func toBytes(v goja.Value) []byte {
	if v == nil || goja.IsUndefined(v) || goja.IsNull(v) {
		return nil
	}
	if b, ok := v.Export().([]byte); ok {
		return b
	}
	// Uint8Array
	if obj, ok := v.(*goja.Object); ok {
		if arr, ok2 := obj.Export().([]any); ok2 {
			out := make([]byte, len(arr))
			for i, x := range arr {
				if n, ok3 := x.(int64); ok3 {
					out[i] = byte(n)
				}
			}
			return out
		}
		// TypedArray 导出为 []byte 的情况 goja 已处理；再试 length 索引
		if length := obj.Get("length"); length != nil {
			n := int(length.ToInteger())
			out := make([]byte, n)
			for i := 0; i < n; i++ {
				out[i] = byte(obj.Get(fmt.Sprint(i)).ToInteger())
			}
			return out
		}
	}
	return []byte(v.String())
}

func newSourceRuntime(id int64, name, script string) *SourceRuntime {
	life, closeRuntime := context.WithCancel(context.Background())
	initCtx, cancelInit := context.WithTimeout(life, 10*time.Second)
	defer cancelInit()
	sr := &SourceRuntime{id: id, name: name, platforms: map[string]map[string]any{}, jobs: make(chan func(), 256), gate: make(chan struct{}, 1), requestCtx: initCtx, life: life, close: closeRuntime}
	vm := goja.New()
	sr.vm = vm

	post := func(fn func()) {
		select {
		case sr.jobs <- fn:
		default:
		}
	}

	// 定时器
	timerSeq := 0
	timers := map[int]chan struct{}{}
	var timerMu sync.Mutex
	schedule := func(fn goja.Callable, ms int64, repeat bool) int {
		timerMu.Lock()
		timerSeq++
		id := timerSeq
		stop := make(chan struct{})
		timers[id] = stop
		timerMu.Unlock()
		go func() {
			defer func() { timerMu.Lock(); delete(timers, id); timerMu.Unlock() }()
			d := time.Duration(ms) * time.Millisecond
			timer := time.NewTimer(max(d, 0))
			defer timer.Stop()
			for {
				select {
				case <-life.Done():
					return
				case <-stop:
					return
				case <-timer.C:
					post(func() { fn(goja.Undefined()) })
					if !repeat {
						return
					}
					timer.Reset(max(d, time.Millisecond))
				}
			}
		}()
		return id
	}
	vm.Set("setTimeout", func(call goja.FunctionCall) goja.Value {
		fn, _ := goja.AssertFunction(call.Argument(0))
		if fn == nil {
			return vm.ToValue(0)
		}
		return vm.ToValue(schedule(fn, call.Argument(1).ToInteger(), false))
	})
	vm.Set("setInterval", func(call goja.FunctionCall) goja.Value {
		fn, _ := goja.AssertFunction(call.Argument(0))
		if fn == nil {
			return vm.ToValue(0)
		}
		return vm.ToValue(schedule(fn, call.Argument(1).ToInteger(), true))
	})
	clearTimer := func(call goja.FunctionCall) goja.Value {
		timerMu.Lock()
		if stop, ok := timers[int(call.Argument(0).ToInteger())]; ok {
			close(stop)
			delete(timers, int(call.Argument(0).ToInteger()))
		}
		timerMu.Unlock()
		return goja.Undefined()
	}
	vm.Set("clearTimeout", clearTimer)
	vm.Set("clearInterval", clearTimer)
	vm.Set("setImmediate", func(call goja.FunctionCall) goja.Value {
		fn, _ := goja.AssertFunction(call.Argument(0))
		if fn != nil {
			post(func() { fn(goja.Undefined()) })
		}
		return vm.ToValue(0)
	})
	vm.Set("clearImmediate", clearTimer)
	vm.Set("queueMicrotask", func(call goja.FunctionCall) goja.Value {
		fn, _ := goja.AssertFunction(call.Argument(0))
		if fn != nil {
			post(func() { fn(goja.Undefined()) })
		}
		return goja.Undefined()
	})

	// lx.request
	lxRequest := func(call goja.FunctionCall) goja.Value {
		rawURL := call.Argument(0).String()
		var opts map[string]any
		cbIdx := 2
		if len(call.Arguments) == 2 {
			cbIdx = 1
		} else if len(call.Arguments) >= 3 {
			if m, ok := call.Argument(1).Export().(map[string]any); ok {
				opts = m
			}
		}
		cb, _ := goja.AssertFunction(call.Argument(cbIdx))
		if cb == nil {
			panic(vm.NewTypeError("lx.request 需要回调函数"))
		}
		reqCtx := sr.requestCtx
		go func() {
			respObj, bodyVal, err := doLxHTTP(reqCtx, rawURL, opts)
			if reqCtx.Err() != nil {
				return
			}
			post(func() {
				if reqCtx.Err() != nil {
					return
				}
				if err != nil {
					cb(goja.Undefined(), vm.NewGoError(err))
					return
				}
				resp := vm.NewObject()
				resp.Set("statusCode", respObj.status)
				resp.Set("statusMessage", respObj.statusText)
				headers := vm.NewObject()
				for k, v := range respObj.headers {
					headers.Set(k, v)
				}
				resp.Set("headers", headers)
				resp.Set("url", respObj.finalURL)
				if respObj.isJSON {
					var parsed any
					if json.Unmarshal(respObj.body, &parsed) == nil {
						resp.Set("body", parsed)
					} else {
						resp.Set("body", string(respObj.body))
					}
				} else {
					resp.Set("body", string(respObj.body))
				}
				raw := vm.NewArrayBuffer(respObj.body)
				_ = raw
				cb(goja.Undefined(), goja.Null(), resp, bodyVal(vm, respObj))
			})
		}()
		return goja.Undefined()
	}

	utils := vm.NewObject()
	bufferObj := vm.NewObject()
	bufferObj.Set("from", func(call goja.FunctionCall) goja.Value {
		// 交给 JS 侧 Buffer.from 处理（prelude 已定义）
		bufFn := vm.Get("Buffer").ToObject(vm).Get("from")
		fn, _ := goja.AssertFunction(bufFn)
		v, _ := fn(goja.Undefined(), call.Arguments...)
		return v
	})
	bufferObj.Set("bufToString", func(call goja.FunctionCall) goja.Value {
		b := toBytes(call.Argument(0))
		enc := "utf8"
		if len(call.Arguments) > 1 {
			enc = strings.ToLower(call.Argument(1).String())
		}
		switch enc {
		case "hex":
			return vm.ToValue(hex.EncodeToString(b))
		case "base64":
			v, _ := vm.RunString(fmt.Sprintf("__b64encode(new Uint8Array(%s))", jsByteArray(b)))
			return v
		default:
			return vm.ToValue(string(b))
		}
	})
	utils.Set("buffer", bufferObj)

	cryptoObj := vm.NewObject()
	cryptoObj.Set("md5", func(call goja.FunctionCall) goja.Value {
		h := md5.Sum(toBytes(call.Argument(0)))
		return vm.ToValue(hex.EncodeToString(h[:]))
	})
	cryptoObj.Set("sha1", func(call goja.FunctionCall) goja.Value {
		h := sha1.Sum(toBytes(call.Argument(0)))
		return vm.ToValue(hex.EncodeToString(h[:]))
	})
	cryptoObj.Set("randomBytes", func(call goja.FunctionCall) goja.Value {
		n := int(call.Argument(0).ToInteger())
		if n <= 0 {
			n = 16
		}
		if n > 1<<20 {
			n = 1 << 20
		}
		b := make([]byte, n)
		rand.Read(b)
		return bytesToJS(vm, b)
	})
	cryptoObj.Set("aesEncrypt", func(call goja.FunctionCall) goja.Value {
		out, err := aesCrypt(toBytes(call.Argument(0)), call.Argument(1).String(),
			toBytes(call.Argument(2)), toBytes(call.Argument(3)), true)
		if err != nil {
			panic(vm.NewGoError(err))
		}
		return bytesToJS(vm, out)
	})
	cryptoObj.Set("aesDecrypt", func(call goja.FunctionCall) goja.Value {
		out, err := aesCrypt(toBytes(call.Argument(0)), call.Argument(1).String(),
			toBytes(call.Argument(2)), toBytes(call.Argument(3)), false)
		if err != nil {
			panic(vm.NewGoError(err))
		}
		return bytesToJS(vm, out)
	})
	cryptoObj.Set("rsaEncrypt", func(call goja.FunctionCall) goja.Value {
		out, err := rsaEncrypt(toBytes(call.Argument(0)), call.Argument(1).String())
		if err != nil {
			panic(vm.NewGoError(err))
		}
		return bytesToJS(vm, out)
	})
	utils.Set("crypto", cryptoObj)

	zlibObj := vm.NewObject()
	zlibObj.Set("inflate", func(call goja.FunctionCall) goja.Value {
		b := toBytes(call.Argument(0))
		p, resolve, reject := vm.NewPromise()
		go func() {
			r, err := zlib.NewReader(bytes.NewReader(b))
			var out []byte
			if err == nil {
				out, err = io.ReadAll(r)
				r.Close()
			}
			if err != nil { // 试 raw deflate
				fr := flate.NewReader(bytes.NewReader(b))
				out, err = io.ReadAll(fr)
				fr.Close()
			}
			post(func() {
				if err != nil {
					reject(vm.NewGoError(err))
				} else {
					resolve(bytesToJS(vm, out))
				}
			})
		}()
		return vm.ToValue(p)
	})
	zlibObj.Set("deflate", func(call goja.FunctionCall) goja.Value {
		b := toBytes(call.Argument(0))
		p, resolve, _ := vm.NewPromise()
		go func() {
			var buf bytes.Buffer
			w := zlib.NewWriter(&buf)
			w.Write(b)
			w.Close()
			out := buf.Bytes()
			post(func() { resolve(bytesToJS(vm, out)) })
		}()
		return vm.ToValue(p)
	})
	utils.Set("zlib", zlibObj)

	lx := vm.NewObject()
	lx.Set("version", "2.6.0")
	lx.Set("env", "desktop")
	events := vm.NewObject()
	events.Set("request", "request")
	events.Set("inited", "inited")
	events.Set("updateAlert", "updateAlert")
	lx.Set("EVENT_NAMES", events)
	info := vm.NewObject()
	info.Set("name", name)
	info.Set("description", "")
	info.Set("version", "1.0.0")
	info.Set("author", "")
	info.Set("homepage", "")
	info.Set("rawScript", script)
	lx.Set("currentScriptInfo", info)
	lx.Set("on", func(call goja.FunctionCall) goja.Value {
		if call.Argument(0).String() == "request" {
			if fn, ok := goja.AssertFunction(call.Argument(1)); ok {
				sr.handler = fn
			}
		}
		return goja.Undefined()
	})
	lx.Set("send", func(call goja.FunctionCall) goja.Value {
		if call.Argument(0).String() != "inited" {
			return goja.Undefined()
		}
		if m, ok := call.Argument(1).Export().(map[string]any); ok {
			if sources, ok := m["sources"].(map[string]any); ok {
				for k, v := range sources {
					entry := map[string]any{"name": k, "type": "music"}
					if vm2, ok := v.(map[string]any); ok {
						for kk, vv := range vm2 {
							entry[kk] = vv
						}
					}
					sr.platforms[k] = entry
				}
			}
		}
		return goja.Undefined()
	})
	lx.Set("request", lxRequest)
	lx.Set("utils", utils)
	vm.Set("lx", lx)

	if _, err := vm.RunString(jsPrelude); err != nil {
		sr.initErr = err
		return sr
	}
	interrupted := make(chan struct{})
	stop := context.AfterFunc(initCtx, func() { vm.Interrupt("脚本初始化超时"); close(interrupted) })
	defer func() {
		if !stop() {
			<-interrupted
		}
		vm.ClearInterrupt()
		sr.requestCtx = life
	}()
	if _, err := vm.RunString(script); err != nil {
		sr.initErr = err
	}
	registration := time.NewTimer(2 * time.Second)
	defer registration.Stop()
	for sr.initErr == nil && (sr.handler == nil || len(sr.platforms) == 0) {
		select {
		case job := <-sr.jobs:
			job()
		case <-registration.C:
			sr.initErr = errors.New("音源未完成注册")
		case <-initCtx.Done():
			sr.initErr = errors.New("脚本初始化超时")
		}
	}
	sr.ready = sr.initErr == nil && sr.handler != nil
	return sr
}

func jsByteArray(b []byte) string {
	parts := make([]string, len(b))
	for i, x := range b {
		parts[i] = fmt.Sprint(x)
	}
	return "[" + strings.Join(parts, ",") + "]"
}

func bytesToJS(vm *goja.Runtime, b []byte) goja.Value {
	v, err := vm.RunString("__wrapBuf(new Uint8Array(" + jsByteArray(b) + "))")
	if err != nil {
		return vm.ToValue(string(b))
	}
	return v
}

type lxResp struct {
	status     int
	statusText string
	headers    map[string]string
	body       []byte
	finalURL   string
	isJSON     bool
	binary     bool
}

func bodyVal(vm *goja.Runtime, r *lxResp) goja.Value {
	if r.binary {
		return bytesToJS(vm, r.body)
	}
	return vm.ToValue(string(r.body))
}

func doLxHTTP(parent context.Context, rawURL string, opts map[string]any) (*lxResp, func(*goja.Runtime, *lxResp) goja.Value, error) {
	if _, err := mediaURL(rawURL); err != nil {
		return nil, nil, err
	}
	method := "GET"
	headers := map[string]string{}
	var body io.Reader
	timeout := 15 * time.Second
	binary := false
	if opts != nil {
		if m, ok := opts["method"].(string); ok && m != "" {
			method = strings.ToUpper(m)
		}
		if h, ok := opts["headers"].(map[string]any); ok {
			for k, v := range h {
				headers[k] = fmt.Sprint(v)
			}
		}
		if t, ok := opts["timeout"].(int64); ok && t > 0 {
			timeout = time.Duration(t) * time.Millisecond
		}
		if b, ok := opts["binary"].(bool); ok {
			binary = b
		}
		if b, present := opts["body"]; present && b != nil {
			switch bv := b.(type) {
			case string:
				body = strings.NewReader(bv)
			case []byte:
				body = bytes.NewReader(bv)
			default:
				// 对象 body 由宿主 JSON 序列化（洛雪客户端行为，脚本默认此约定）
				data, _ := json.Marshal(bv)
				body = bytes.NewReader(data)
				hasCT := false
				for k := range headers {
					if strings.EqualFold(k, "content-type") {
						hasCT = true
					}
				}
				if !hasCT {
					headers["Content-Type"] = "application/json"
				}
			}
		} else if f, ok := opts["form"].(map[string]any); ok {
			vals := url.Values{}
			for k, v := range f {
				vals.Set(k, fmt.Sprint(v))
			}
			body = strings.NewReader(vals.Encode())
			headers["Content-Type"] = "application/x-www-form-urlencoded"
		}
	}
	ctx, cancel := context.WithTimeout(parent, timeout)
	defer cancel()
	req, err := http.NewRequestWithContext(ctx, method, rawURL, body)
	if err != nil {
		return nil, nil, err
	}
	for k, v := range headers {
		req.Header.Set(k, v)
	}
	if req.Header.Get("User-Agent") == "" {
		req.Header.Set("User-Agent", "Mozilla/5.0 (Windows NT 10.0; Win64; x64) AppleWebKit/537.36 (KHTML, like Gecko) Chrome/124.0.0.0 Safari/537.36")
	}
	resp, err := lxHTTPClient.Do(req)
	if err != nil {
		return nil, nil, err
	}
	defer resp.Body.Close()
	data, err := io.ReadAll(io.LimitReader(resp.Body, 8<<20))
	if err != nil {
		return nil, nil, err
	}
	hdrs := map[string]string{}
	for k, v := range resp.Header {
		hdrs[strings.ToLower(k)] = strings.Join(v, ", ")
	}
	return &lxResp{
		status: resp.StatusCode, statusText: resp.Status, headers: hdrs,
		body: data, finalURL: resp.Request.URL.String(),
		isJSON: strings.Contains(hdrs["content-type"], "json"), binary: binary,
	}, bodyVal, nil
}

// 调用音源 handler，等待 Promise 落定
func (sr *SourceRuntime) invoke(parent context.Context, action string, info map[string]any) (any, error) {
	if !sr.ready {
		return nil, errors.New("音源脚本未就绪")
	}
	select {
	case sr.gate <- struct{}{}:
	case <-parent.Done():
		return nil, parent.Err()
	case <-sr.life.Done():
		return nil, sr.life.Err()
	}
	defer func() { <-sr.gate }()
	if parent.Err() != nil {
		return nil, parent.Err()
	}
	ctx, cancel := context.WithCancel(parent)
	stopLife := context.AfterFunc(sr.life, cancel)
	vm := sr.vm
	sr.requestCtx = ctx
	interrupted := make(chan struct{})
	stop := context.AfterFunc(ctx, func() { vm.Interrupt("音源调用超时"); close(interrupted) })
	defer func() {
		stopLife()
		if !stop() {
			<-interrupted
		}
		cancel()
		vm.ClearInterrupt()
		sr.requestCtx = sr.life
	}()
	// A timed-out request may still have queued callbacks. Drop them before invoking another track.
	for pending := len(sr.jobs); pending > 0; pending-- {
		<-sr.jobs
	}
	arg := vm.NewObject()
	arg.Set("source", info["source"])
	arg.Set("action", action)
	arg.Set("info", info)
	val, err := sr.handler(goja.Undefined(), arg)
	if err != nil {
		return nil, err
	}
	promise, ok := val.Export().(*goja.Promise)
	if !ok {
		return val.Export(), nil
	}
	for promise.State() == goja.PromiseStatePending {
		select {
		case <-ctx.Done():
			return nil, ctx.Err()
		case job := <-sr.jobs:
			job()
		}
	}
	if promise.State() == goja.PromiseStateRejected {
		return nil, errors.New(promise.Result().String())
	}
	return promise.Result().Export(), nil
}

func aesCrypt(data []byte, mode string, key, iv []byte, encrypt bool) ([]byte, error) {
	block, err := aes.NewCipher(key)
	if err != nil {
		return nil, err
	}
	mode = strings.ToLower(mode)
	switch {
	case strings.Contains(mode, "ecb"):
		if encrypt {
			data = pkcs7Pad(data, aes.BlockSize)
			out := make([]byte, len(data))
			for i := 0; i < len(data); i += aes.BlockSize {
				block.Encrypt(out[i:], data[i:])
			}
			return out, nil
		}
		out := make([]byte, len(data))
		for i := 0; i+aes.BlockSize <= len(data); i += aes.BlockSize {
			block.Decrypt(out[i:], data[i:])
		}
		return pkcs7Unpad(out), nil
	case strings.Contains(mode, "cbc"):
		if len(iv) < aes.BlockSize {
			iv = append(iv, make([]byte, aes.BlockSize-len(iv))...)
		}
		if encrypt {
			data = pkcs7Pad(data, aes.BlockSize)
			out := make([]byte, len(data))
			cipher.NewCBCEncrypter(block, iv[:aes.BlockSize]).CryptBlocks(out, data)
			return out, nil
		}
		out := make([]byte, len(data))
		cipher.NewCBCDecrypter(block, iv[:aes.BlockSize]).CryptBlocks(out, data)
		return pkcs7Unpad(out), nil
	default:
		return nil, fmt.Errorf("不支持的 AES 模式 %s", mode)
	}
}

func pkcs7Pad(b []byte, size int) []byte {
	n := size - len(b)%size
	return append(b, bytes.Repeat([]byte{byte(n)}, n)...)
}
func pkcs7Unpad(b []byte) []byte {
	if len(b) == 0 {
		return b
	}
	n := int(b[len(b)-1])
	if n > 0 && n <= aes.BlockSize && n <= len(b) {
		return b[:len(b)-n]
	}
	return b
}

func rsaEncrypt(data []byte, pemKey string) ([]byte, error) {
	block, _ := pem.Decode([]byte(pemKey))
	if block == nil {
		return nil, errors.New("RSA 公钥解析失败")
	}
	pubAny, err := x509.ParsePKIXPublicKey(block.Bytes)
	if err != nil {
		if cert, err2 := x509.ParseCertificate(block.Bytes); err2 == nil {
			pubAny = cert.PublicKey
		} else {
			return nil, err
		}
	}
	pub, ok := pubAny.(*rsa.PublicKey)
	if !ok {
		return nil, errors.New("不是 RSA 公钥")
	}
	return rsa.EncryptPKCS1v15(rand.Reader, pub, data)
}
