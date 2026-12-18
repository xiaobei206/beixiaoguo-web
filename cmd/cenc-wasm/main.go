//go:build js && wasm

package main

import (
	"encoding/hex"
	"encoding/json"
	"errors"
	"fmt"
	"math"
	"sync"
	"syscall/js"
	"time"

	"github.com/xiaobei206/beixiaoguo-web/internal/cenc"
)

const (
	targetIdleLayoutCount  = 8
	maxLayoutCount         = 64
	leaseIdleTimeoutMillis = int64(45 * 60 * 1000)
)

type layoutLease struct { lastDecryptAt int64 }
type layoutEntry struct {
	layout *cenc.Layout
	total int64
	expiresAt int64
	lastUsed int64
	leases map[string]layoutLease
	fmp4Mu *sync.Mutex
}
type openFlight struct {
	done chan struct{}
	err error
}

var layoutsMu sync.Mutex
var layouts = make(map[string]layoutEntry)
var openingLayouts = make(map[string]*openFlight)

func main() {
	js.Global().Set("__BXG_CENC", js.ValueOf(map[string]any{
		"open": js.FuncOf(openCENC),
		"decrypt": js.FuncOf(decryptCENC),
		"release": js.FuncOf(releaseCENC),
		"close": js.FuncOf(releaseCENC),
		"fmp4Info": js.FuncOf(fmp4InfoCENC),
		"touch": js.FuncOf(touchCENC),
		"buildInitSegments": js.FuncOf(buildFMP4InitCENC),
		"buildGopSegments": js.FuncOf(buildFMP4GopCENC),
		"ping": js.FuncOf(func(js.Value, []js.Value) any { return true }),
	}))
	if ready := js.Global().Get("__BXG_CENC_READY_CALLBACK"); ready.Type() == js.TypeFunction {
		ready.Invoke()
	}
	select {}
}

func openCENC(_ js.Value,args []js.Value) any {
	return promise(func()(any,error){
		if len(args)<5{return nil,errors.New("cenc.open needs id, total size, key hex, expiry and lease id")}
		id:=args[0].String()
		total, ok := safeJSInt64(args[1])
		if !ok || total <= 0 { return nil, errors.New("invalid CENC media size") }
		keyHex:=args[2].String()
		exp, ok := safeJSInt64(args[3])
		if !ok || exp <= time.Now().UnixMilli() { return nil, errors.New("invalid CENC session expiry") }
		leaseID:=args[4].String()
		if id==""||leaseID=="" {return nil,errors.New("invalid CENC session parameters")}
		return openLayoutWithLease(id,total,keyHex,exp,leaseID)
	})
}

func openLayoutWithLease(id string,total int64,keyHex string,exp int64,leaseID string)(any,error){
	for {
		now:=time.Now().UnixMilli()
		layoutsMu.Lock()
		purgeExpired(now)
		if cached,ok:=layouts[id];ok&&(cached.expiresAt>now||len(cached.leases)>0){
			if cached.total>0&&cached.total!=total { layoutsMu.Unlock(); return nil,errors.New("CENC layout identifier reused with a different media size") }
			if cached.total==0 { cached.total=total }
			if cached.fmp4Mu==nil { cached.fmp4Mu=&sync.Mutex{} }
			if cached.leases==nil{cached.leases=make(map[string]layoutLease)}
			cached.leases[leaseID]=layoutLease{lastDecryptAt:now}
			if exp>cached.expiresAt{cached.expiresAt=exp}
			cached.lastUsed=now
			layouts[id]=cached
			layoutsMu.Unlock()
			return map[string]any{"protected":cached.layout.IsProtected(),"cached":true},nil
		}
		if pending,ok:=openingLayouts[id];ok{
			done:=pending.done
			layoutsMu.Unlock()
			<-done
			if pending.err!=nil{return nil,pending.err}
			continue
		}
		if len(layouts)+len(openingLayouts)>=maxLayoutCount{
			layoutsMu.Unlock()
			return nil,errors.New("CENC active layout capacity exceeded")
		}
		pending:=&openFlight{done:make(chan struct{})}
		openingLayouts[id]=pending
		layoutsMu.Unlock()

		layout,err:=parseCENCLayout(id,total,keyHex)
		layoutsMu.Lock()
		if err==nil{
			now=time.Now().UnixMilli()
			if exp<=now{err=errors.New("CENC media session expired while opening layout")}else{
				layouts[id]=layoutEntry{
					layout:layout,total:total,expiresAt:exp,lastUsed:now,fmp4Mu:&sync.Mutex{},
					leases:map[string]layoutLease{leaseID:{lastDecryptAt:now}},
				}
				purgeExpired(now)
			}
		}
		pending.err=err
		delete(openingLayouts,id)
		close(pending.done)
		layoutsMu.Unlock()
		if err!=nil{return nil,err}
		return map[string]any{"protected":true,"cached":false},nil
	}
}

func parseCENCLayout(id string,total int64,keyHex string)(*cenc.Layout,error){
	key,err:=hex.DecodeString(keyHex)
	if err!=nil||len(key)!=16{return nil,cenc.ErrInvalidKey}
	defer func(){for i:=range key{key[i]=0}}()
	fetch:=func(offset,count int64)([]byte,error){
		if offset<0||count<0||offset>total||count>total-offset{return nil,errors.New("CENC fetch range outside media file")}
		if count==0{return []byte{},nil}
		fn:=js.Global().Get("__BXG_CENC_FETCH_RANGE")
		if fn.Type()!=js.TypeFunction{return nil,errors.New("CENC range callback is not installed")}
		value,err:=awaitPromise(fn.Invoke(id,offset,count))
		if err!=nil{return nil,err}
		if value.Type()!=js.TypeObject||value.Get("byteLength").Type()!=js.TypeNumber{return nil,errors.New("CENC callback did not return Uint8Array")}
		length:=value.Get("byteLength").Int()
		if int64(length)!=count{return nil,fmt.Errorf("CENC callback returned %d bytes; expected %d",length,count)}
		data:=make([]byte,length)
		js.CopyBytesToGo(data,value)
		return data,nil
	}
	layout,err:=cenc.Open(total,key,fetch)
	if err!=nil{return nil,err}
	if !layout.IsProtected(){return nil,errors.New("MP4 contains no protected CENC samples")}
	return layout,nil
}


func touchCENC(_ js.Value, args []js.Value) any {
	if len(args) < 2 {
		return promise(func() (any, error) { return nil, errors.New("cenc.touch needs layout id and lease id") })
	}
	id, leaseID := args[0].String(), args[1].String()
	return promise(func() (any, error) {
		if _, _, _, err := layoutWithLease(id, leaseID); err != nil { return nil, err }
		return true, nil
	})
}

func fmp4InfoCENC(_ js.Value,args []js.Value) any {
	if len(args)<2 { return promise(func()(any,error){return nil,errors.New("cenc.fmp4Info needs layout id and lease id")}) }
	id,leaseID:=args[0].String(),args[1].String()
	return promise(func()(any,error){
		layout,_,mu,err:=layoutWithLease(id,leaseID); if err!=nil{return nil,err}
		mu.Lock(); defer mu.Unlock()
		return layout.FMP4Metadata()
	})
}

func bytesToJS(data []byte) js.Value {
	arr := js.Global().Get("Uint8Array").New(len(data))
	if len(data) > 0 { js.CopyBytesToJS(arr, data) }
	return arr
}

func promiseJS(f func() (js.Value, error)) js.Value {
	var executor js.Func
	executor = js.FuncOf(func(_ js.Value, args []js.Value) any {
		resolve, reject := args[0], args[1]
		go func() {
			defer executor.Release()
			value, err := f()
			if err != nil {
				reject.Invoke(js.Global().Get("Error").New(err.Error()))
				return
			}
			resolve.Invoke(value)
		}()
		return nil
	})
	return js.Global().Get("Promise").New(executor)
}

func buildFMP4InitCENC(_ js.Value, args []js.Value) any {
	if len(args) < 2 {
		return promise(func() (any, error) { return nil, errors.New("cenc.buildInitSegments needs layout id and lease id") })
	}
	id, leaseID := args[0].String(), args[1].String()
	return promiseJS(func() (js.Value, error) {
		layout, _, mu, err := layoutWithLease(id, leaseID)
		if err != nil { return js.Undefined(), err }
		mu.Lock()
		defer mu.Unlock()
		res, err := layout.BuildFMP4InitSegments()
		if err != nil { return js.Undefined(), err }
		defer func() {
			for i := range res.VideoInit { res.VideoInit[i] = 0 }
			for i := range res.AudioInit { res.AudioInit[i] = 0 }
		}()
		infoRaw, err := json.Marshal(res.Info)
		if err != nil { return js.Undefined(), err }
		obj := js.Global().Get("Object").New()
		obj.Set("info", js.Global().Get("JSON").Call("parse", string(infoRaw)))
		obj.Set("videoInit", bytesToJS(res.VideoInit))
		obj.Set("audioInit", bytesToJS(res.AudioInit))
		return obj, nil
	})
}

func buildFMP4GopCENC(_ js.Value, args []js.Value) any {
	if len(args) < 3 {
		return promise(func() (any, error) { return nil, errors.New("cenc.buildGopSegments needs layout id, GOP index and lease id") })
	}
	id := args[0].String()
	gopValue := args[1].Float()
	leaseID := args[2].String()
	if gopValue < 0 || gopValue > 1000000 || gopValue != float64(int(gopValue)) {
		return promise(func() (any, error) { return nil, errors.New("invalid CENC GOP index") })
	}
	return promiseJS(func() (js.Value, error) {
		layout, total, mu, err := layoutWithLease(id, leaseID)
		if err != nil { return js.Undefined(), err }
		mu.Lock()
		defer mu.Unlock()
		res, err := layout.BuildFMP4GopSegments(int(gopValue), cencRangeFetcher(id, total))
		if err != nil { return js.Undefined(), err }
		defer func() {
			for i := range res.VideoSegment { res.VideoSegment[i] = 0 }
			for i := range res.AudioSegment { res.AudioSegment[i] = 0 }
		}()
		obj := js.Global().Get("Object").New()
		obj.Set("videoSegment", bytesToJS(res.VideoSegment))
		obj.Set("audioSegment", bytesToJS(res.AudioSegment))
		obj.Set("startSec", res.StartSec)
		obj.Set("endSec", res.EndSec)
		obj.Set("videoSamples", res.VideoSamples)
		obj.Set("audioSamples", res.AudioSamples)
		obj.Set("rangeRequests", res.RangeRequests)
		obj.Set("rangeBytes", float64(res.RangeBytes))
		return obj, nil
	})
}

func layoutWithLease(id,leaseID string)(*cenc.Layout,int64,*sync.Mutex,error){
	if id==""||leaseID=="" { return nil,0,nil,errors.New("CENC layout id and lease id are required") }
	now:=time.Now().UnixMilli()
	layoutsMu.Lock(); defer layoutsMu.Unlock()
	purgeExpired(now)
	entry,ok:=layouts[id]; if !ok||entry.layout==nil { return nil,0,nil,errors.New("CENC layout is not open") }
	lease,ok:=entry.leases[leaseID]; if !ok { return nil,0,nil,errors.New("CENC layout lease is not active") }
	lease.lastDecryptAt=now; entry.leases[leaseID]=lease; entry.lastUsed=now
	if entry.fmp4Mu==nil { entry.fmp4Mu=&sync.Mutex{} }
	layouts[id]=entry
	return entry.layout,entry.total,entry.fmp4Mu,nil
}

func cencRangeFetcher(id string,total int64)cenc.Fetch {
	return func(offset,count int64)([]byte,error){
		if offset<0||count<0||offset>total||count>total-offset { return nil,errors.New("CENC GOP Range outside media file") }
		if count==0 { return []byte{},nil }
		fn:=js.Global().Get("__BXG_CENC_FETCH_RANGE")
		if fn.Type()!=js.TypeFunction { return nil,errors.New("CENC Range callback is not installed") }
		value,err:=awaitPromise(fn.Invoke(id,offset,count)); if err!=nil{return nil,err}
		if value.Type()!=js.TypeObject||value.Get("byteLength").Type()!=js.TypeNumber { return nil,errors.New("CENC Range callback did not return Uint8Array") }
		length:=value.Get("byteLength").Int()
		if int64(length)!=count { return nil,fmt.Errorf("CENC Range callback returned %d bytes; expected %d",length,count) }
		data:=make([]byte,length); js.CopyBytesToGo(data,value); return data,nil
	}
}

func safeJSInt64(v js.Value) (int64, bool) {
	if v.Type() != js.TypeNumber { return 0, false }
	f := v.Float()
	if math.IsNaN(f) || math.IsInf(f, 0) || f < 0 || f > float64(1<<53-1) || f != math.Trunc(f) { return 0, false }
	return int64(f), true
}

func decryptCENC(_ js.Value,args []js.Value) any{
	if len(args)<4{return false}
	id:=args[0].String()
	offset, validOffset := safeJSInt64(args[1])
	value:=args[2]
	leaseID:=args[3].String()
	if id==""||leaseID==""||!validOffset||value.Type()!=js.TypeObject||value.IsNull()||value.Get("byteLength").Type()!=js.TypeNumber{return false}
	byteLength, validLength := safeJSInt64(value.Get("byteLength"))
	if !validLength || byteLength > int64(int(^uint(0)>>1)) { return false }
	now:=time.Now().UnixMilli()
	layoutsMu.Lock()
	purgeExpired(now)
	entry,ok:=layouts[id]
	if ok{
		lease,exists:=entry.leases[leaseID]
		if !exists{ok=false}else{
			lease.lastDecryptAt=now
			entry.leases[leaseID]=lease
			entry.lastUsed=now
			layouts[id]=entry
		}
	}
	layoutsMu.Unlock()
	if !ok||entry.layout==nil{return false}
	data:=make([]byte,int(byteLength))
	js.CopyBytesToGo(data,value)
	entry.layout.Decrypt(data,offset)
	js.CopyBytesToJS(value,data)
	return true
}

func releaseCENC(_ js.Value,args []js.Value) any{
	if len(args)<2{return false}
	id:=args[0].String()
	leaseID:=args[1].String()
	if id==""||leaseID==""{return false}
	layoutsMu.Lock()
	if entry,ok:=layouts[id];ok{
		delete(entry.leases,leaseID)
		entry.lastUsed=time.Now().UnixMilli()
		layouts[id]=entry
		purgeExpired(time.Now().UnixMilli())
	}
	layoutsMu.Unlock()
	return true
}

func purgeExpired(now int64){
	for id,entry:=range layouts{
		for leaseID,lease:=range entry.leases{
			if now-lease.lastDecryptAt>=leaseIdleTimeoutMillis{delete(entry.leases,leaseID)}
		}
		if entry.expiresAt<=now&&len(entry.leases)==0{delete(layouts,id);continue}
		layouts[id]=entry
	}
	trimIdleLayouts()
}

func trimIdleLayouts(){
	for len(layouts)>targetIdleLayoutCount{
		var candidate string
		var oldest int64
		for id,entry:=range layouts{
			if len(entry.leases)>0{continue}
			if candidate==""||entry.lastUsed<oldest{candidate=id;oldest=entry.lastUsed}
		}
		if candidate==""{return}
		delete(layouts,candidate)
	}
}

func promise(f func()(any,error)) js.Value{
	var executor js.Func
	executor=js.FuncOf(func(_ js.Value,args []js.Value)any{
		resolve,reject:=args[0],args[1]
		go func(){
			defer executor.Release()
			value,err:=f()
			if err!=nil{reject.Invoke(js.Global().Get("Error").New(err.Error()));return}
			raw,err:=json.Marshal(value)
			if err!=nil{reject.Invoke(js.Global().Get("Error").New(err.Error()));return}
			resolve.Invoke(string(raw))
		}()
		return nil
	})
	return js.Global().Get("Promise").New(executor)
}

func awaitPromise(p js.Value)(js.Value,error){
	if p.Type()!=js.TypeObject||p.Get("then").Type()!=js.TypeFunction{return p,nil}
	type result struct{value js.Value;err error}
	done:=make(chan result,1)
	onOK:=js.FuncOf(func(_ js.Value,args []js.Value)any{
		if len(args)==0{done<-result{value:js.Undefined()}}else{done<-result{value:args[0]}}
		return nil
	})
	onErr:=js.FuncOf(func(_ js.Value,args []js.Value)any{
		err:=errors.New("CENC range callback failed")
		if len(args)>0{
			if value:=args[0];value.Type()==js.TypeObject&&value.Get("message").Type()==js.TypeString{err=errors.New(value.Get("message").String())}else{err=errors.New(value.String())}
		}
		done<-result{err:err}
		return nil
	})
	p.Call("then",onOK,onErr)
	out:=<-done
	onOK.Release()
	onErr.Release()
	return out.value,out.err
}
