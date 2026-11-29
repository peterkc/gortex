package store_pebble

import (
    "context"
    "encoding/binary"
    "encoding/json"
)

// Read actual sealed keys. Keep the untouched physical rows in the product
// observer. A posting is read from its block, never inferred from document text.
func (s *Snapshot) W3ProfileFamilies(ctx context.Context) error {
    return W3ProductRows("profile-families.ndjson.gz",true,func(enc *json.Encoder) error {
        emit:=func(fam string,key,val any)error{return enc.Encode([3]any{fam,key,val})}
        return scanRange(ctx,s,nil,nil,func(k,v []byte)(bool,error){
            if k[0]!=familyCount && k[0]!=familySymbol { return true,nil }
            tail:=k[1:]
            next:=func()(string,error){ part,rest,err:=readKeyString(tail);tail=rest;return part,err }
            var fields []string
            if k[0]==familyCount {
                for len(tail)>0 {part,err:=next(); if err!=nil{return false,err};fields=append(fields,part)}
                n,err:=decodeCount(v); if err!=nil{return false,err};return true,emit("counter",fields,n)
            }
            kind,err:=next(); if err!=nil{return false,err}
            switch kind {
            case "doc":
                d,err:=searchReadDoc(v); if err!=nil{return false,err};return true,emit("doc",d.ID,d)
            case "post":
                for range 3 {part,err:=next(); if err!=nil{return false,err};fields=append(fields,part)}
                if len(tail)!=8{return false,invalid("posting key tail")}
                _,err=searchReadBlock(v,searchBlockQuery{},func(p searchPosting)error{
                    d,err:=point(s,binary.BigEndian.AppendUint64(searchKey("doc"),uint64(p.Rowid)),searchReadDoc)
                    if err!=nil{return err};if d.ID==""||d.Rowid!=p.Rowid{return invalid("no posting document")}
                    return emit("posting",[]string{fields[0],fields[1],fields[2],d.ID},p.NodePresent)
                });return true,err
            case "stats":
                stats,err:=searchReadStats(v); if err!=nil{return false,err};return true,emit("stats","global",stats)
            case "prefix-df":
                prefix,err:=next();if err!=nil{return false,err};if len(tail)!=0{return false,invalid("prefix key tail")}
                c:=recordCursor{buf:v};n,id:=c.integer(),c.integer();if err:=c.finish();err!=nil{return false,err};return true,emit("prefix-df",prefix,[]int{n,id})
            case "exact","term":
                for len(tail)>0 {part,err:=next(); if err!=nil{return false,err};fields=append(fields,part)}
                return true,emit(kind,fields,string(v))
            default:return false,invalid("unrecognized symbol family")
            }
        })
    })
}
