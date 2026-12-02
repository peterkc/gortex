// W3 disposable export instrumentation. Never copy to the product branch.
package indexer

import (
    "crypto/sha256"
    "encoding/json"
    "errors"
    "fmt"
    "iter"
    "os"
    "path/filepath"
    "strconv"
    "strings"
    "sync"
    "time"
    "unicode/utf8"

    "github.com/zzet/gortex/internal/contracts"
    "github.com/zzet/gortex/internal/graph/store_pebble"
)

// The following hooks are called only by the exact pinned product worker.
// Source changes are applied to disposable exports; no production binary uses them.
func w3K3ProductEnabled() bool {
	return os.Getenv("W3_PRODUCT_CHILD") == "1" && os.Getenv("W3_SCOPE") == "supported"
}

func w3K3ProductEvidence(tag string, key, value any) error {
	if !w3K3ProductEnabled() { return nil }
	return w3ProductAppend("k3-supported-inputs.ndjson", []any{tag,key,value})
}

func w3ProductAppend(name string,value any)(err error){
	f,err:=os.OpenFile(filepath.Join(os.Getenv("W3_OUT"),name),os.O_WRONLY|os.O_CREATE|os.O_APPEND,0600)
	if err!=nil{return err}
	defer func(){err=errors.Join(err,f.Close())}()
	return json.NewEncoder(f).Encode(value)
}

var w3ProductSampleMu sync.Mutex

func w3ProductSample(tag,event string,elapsed int64,stageErr error)error{
	w3ProductSampleMu.Lock()
	defer w3ProductSampleMu.Unlock()
	data,err:=os.ReadFile("/proc/self/status")
	if err!=nil{return err}
	var rss,hwm uint64
	var haveRSS,haveHWM bool
	for _,line:=range strings.Split(string(data),"\n"){
		fields:=strings.Fields(line)
		if len(fields)!=3 || fields[2]!="kB"{continue}
		if fields[0]!="VmRSS:" && fields[0]!="VmHWM:"{continue}
		v,e:=strconv.ParseUint(fields[1],10,64)
		if e!=nil{return e}
		if fields[0]=="VmRSS:"{rss=v*1024;haveRSS=true}else{hwm=v*1024;haveHWM=true}
	}
	if !haveRSS||!haveHWM{return errors.New("missing Linux RSS/HWM")}
	var failure string
	if stageErr!=nil{failure=stageErr.Error()}
	return w3ProductAppend("stage-samples.ndjson",map[string]any{"stage":tag,"event":event,"pid":os.Getpid(),"time_ns":time.Now().UnixNano(),"elapsed_ns":elapsed,"rss_bytes":rss,"hwm_bytes":hwm,"error":failure})
}

func w3ProductStage(tag string)func(error)error{
	if os.Getenv("W3_PRODUCT_CHILD")!="1"{return func(err error)error{return err}}
	started:=time.Now()
	entryErr:=w3ProductSample(tag,"entry",0,nil)
	stop:=make(chan struct{})
	done:=make(chan error,1)
	go func(){
		ticker:=time.NewTicker(100*time.Millisecond)
		defer ticker.Stop()
		for{
			select{
			case <-stop:done<-nil;return
			case <-ticker.C:
				if err:=w3ProductSample(tag,"sample",time.Since(started).Nanoseconds(),nil);err!=nil{done<-err;return}
			}
		}
	}()
	return func(err error)error{
		close(stop)
		sampleErr:=<-done
		return errors.Join(err,entryErr,sampleErr,w3ProductSample(tag,"exit",time.Since(started).Nanoseconds(),err))
	}
}

func w3ProductReceipt(input rebuildInput, extractorRecipe, key rebuildDigest, raw []byte, base store_pebble.ParseFacts, facts *contracts.FileFacts, reused bool) error {
	if os.Getenv("W3_PRODUCT_CHILD") != "1" {
		return nil
	}
	if os.Getenv("W3_OUT") == "" {
		return errors.New("missing W3_OUT for parse receipt")
	}
	if !utf8.ValidString(input.Path) {
		return fmt.Errorf("parse receipt owner %q is not valid UTF-8", input.Path)
	}
	hints, err := w3K1Project(base.Edges)
	if err != nil {
		return fmt.Errorf("parse receipt %q: %w", input.Path, err)
	}
	// Preserve every producer in actual admission order, including duplicate
	// node IDs and edge keys; a receipt is not a final winner graph.
	record := map[string]any{
		"input": input, "key": fmt.Sprintf("%x", key), "sha256": fmt.Sprintf("%x", sha256.Sum256(raw)),
		"payload_bytes": len(raw), "base": base, "contract_facts": facts, "reused": reused,
		"extractor_recipe": fmt.Sprintf("%x", extractorRecipe), "receiver_hints_v1": hints,
	}
	if err := w3ProductAppend("parse-receipts.ndjson", record); err != nil {
		return err
	}
	if os.Getenv("W3_SCOPE") == "supported" && !rebuildLinkedExtractor(base.EffectiveLanguage) {
		// These named support inputs are checked against the frozen manifest.
		// Their language is recorded above; this is not D72 link-free proof.
		switch filepath.Base(input.Path) {
		case ".gortex.yaml", ".gitignore", "go.mod", "go.sum", "go.work", "go.work.sum",
			"package.json", "package-lock.json", "tsconfig.json", "jsconfig.json":
		default:
			return fmt.Errorf("supported W3 input %q admitted deferred language %q", input.Path, base.EffectiveLanguage)
		}
	}
	return nil
}

func w3ProductCensus(c *rebuildExtractorCensus)error{
	if os.Getenv("W3_PRODUCT_CHILD")!="1"{return nil}
	return w3ProductAppend("census.ndjson",map[string]any{"admitted":c.admitted,"by_path":c.byPath,"by_id":c.byID,"origins":c.originByGraphPath})
}

func w3ProductEarlyIDs(tag string,ids rebuildEarlyContractIDs)error{
	if os.Getenv("W3_PRODUCT_CHILD")!="1"{return nil}
	return w3ProductAppend("early-contract-ids.ndjson",map[string]any{"cut":tag,"ids":ids})
}

func w3ProductAccepted(input rebuildInput,raw []byte)error{
	if os.Getenv("W3_PRODUCT_CHILD")!="1"{return nil}
	return w3ProductAppend("accepted-inputs.ndjson",[]any{"file",input.Path,fmt.Sprintf("%x",sha256.Sum256(raw))})
}


func w3ProductRun(tag string, f func()error)error{
	stop:=w3ProductStage(tag)
	return stop(f())
}

func w3ProductContractFacts(tag string,value any)error{
	if os.Getenv("W3_PRODUCT_CHILD")!="1"{return nil}
	return w3ProductAppend("contract-trace.ndjson",map[string]any{"tag":tag,"value":value})
}

func w3ProductSpill() int {
	if os.Getenv("W3_PRODUCT_CHILD")!="1" { return 1<<20 }
	if os.Getenv("W3_SPILL_BYTES")=="1" { return 1 }
	return 1<<20
}

func w3ProductContractIDs(tag string,seq iter.Seq2[string,error])error{
    if os.Getenv("W3_PRODUCT_CHILD")!="1"{return nil}
    return store_pebble.W3ProductRows(tag+".ndjson",false,func(enc *json.Encoder)error{
        for id,err:=range seq{
            if err!=nil{return err}
            if err:=enc.Encode([]any{"contract-ID",id,id});err!=nil{return err}
        }
        return nil
    })
}

func w3ProductRead(kind,path string)error{
    if os.Getenv("W3_PRODUCT_CHILD")!="1"{return nil}
    if err := w3C5AfterParse(kind, path); err != nil { return err }
    return w3ProductAppend("source-extraction-events.ndjson",map[string]any{"event":kind,"path":path,"pid":os.Getpid(),"time_ns":time.Now().UnixNano()})
}

func w3ProductResult(stage string,value any)error{
    if os.Getenv("W3_PRODUCT_CHILD")!="1"{return nil}
    spill := w3ProductSpill()
    row := map[string]any{"stage":stage,"spill_threshold":spill,"value":value}
    switch stage {
    case "RebuildCapabilities":
        row["effective_spill_threshold_bytes"] = w3OptionAReceiverThreshold(spill)
    case "RunRebuildTemporal", "contractSourceCapture":
        row["effective_spill_threshold_bytes"] = spill
    }
    return w3ProductAppend("stage-results.ndjson",row)
}

func w3ProductHeldHost(file, supported, deferred, cause, event string) error {
    if os.Getenv("W3_PRODUCT_CHILD") != "1" { return nil }
    return w3ProductAppend("ac54-held-host.ndjson", map[string]string{
        "file": file, "supported": supported, "deferred": deferred, "cause": cause, "event": event,
    })
}
