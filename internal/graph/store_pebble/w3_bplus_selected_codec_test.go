// Disposable B+ mixed floor codec. The supported receipt guards stay unchanged.
package store_pebble

import (
	"bytes"
	"crypto/sha256"
	"encoding/json"
	"flag"
	"fmt"
	"io"
	"math"
	"os"
	"path/filepath"
	"slices"
	"testing"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/graph"
)

type w3BPlusSpec struct {
	Scope string `json:"scope"`
	Arm string `json:"arm"`
	Spill int `json:"spill"`
	Cut string `json:"cut"`
	Native w3K3EdgeInput `json:"native_selected"`
	Typed w3K3EdgeInput `json:"native_typed"`
	Physical w3K3EdgeInput `json:"physical"`
}

func w3BPlusOwnerKind(k graph.EdgeKind) bool {
	return k == graph.EdgeProvides || k == graph.EdgeConsumes || k == graph.EdgeHandlesRoute
}

// Reconstruct exact selected rows from the independent native prewrite/type
// streams. The Python caller separately qualifies the full selected registry.
func w3BPlusSelectedCheck(s w3BPlusSpec) (map[string]int, error) {
	if s.Scope != "mixed" || !((s.Arm == "PRODUCT" && s.Spill == 1<<20) || (s.Arm == "PRODUCT-1" && s.Spill == 1)) {
		return nil, fmt.Errorf("foreign mixed arm or spill")
	}
	private := s.Cut == "pre-framework-1" || s.Cut == "post-frameworks" || s.Cut == "post-external-calls"
	terminal := s.Cut == "published-contracts" || s.Cut == "publication"
	if !private && !terminal && s.Cut != "published-relations" {
		return nil, fmt.Errorf("foreign mixed cut")
	}
	if filepath.Base(s.Physical.Path) != s.Cut+"-physical.ndjson.gz" || filepath.Base(filepath.Dir(s.Physical.Path)) != s.Arm {
		return nil, fmt.Errorf("foreign mixed physical path")
	}
	if filepath.Base(s.Native.Path) != "native-contracts-before-write.ndjson" || filepath.Base(s.Typed.Path) != "native-k3-typed.ndjson" || filepath.Dir(s.Native.Path) != filepath.Dir(s.Typed.Path) || filepath.Base(filepath.Dir(s.Native.Path)) != "ORACLE-D72-SELECTED" {
		return nil, fmt.Errorf("foreign selected native path")
	}
	identity := func(parts []json.RawMessage) string { return string(parts[0])+"\x00"+string(parts[1]) }
	typed := map[string]json.RawMessage{}
	var charged int64
	charge := func(n int) error {
		charged += int64(n)
		if charged > w3K3EdgeMaxProjection { return fmt.Errorf("selected codec resource limit") }
		return nil
	}
	if err := w3K3EdgeRead(s.Typed,false,func(line []byte) error {
		parts,err:=w3K3EdgeArray(line,3); if err!=nil{return err}
		key:=identity(parts)
		if _,ok:=typed[key];ok{return fmt.Errorf("duplicate native typed identity")}
		typed[key]=bytes.Clone(parts[2]); return charge(96+len(key)+len(parts[2]))
	});err!=nil{return nil,err}
	want:=map[string][]byte{}
	nodes:=map[string]bool{}
	edges:=map[string]bool{}
	put:=func(k,v []byte)error{
		if _,ok:=want[string(k)];ok{return fmt.Errorf("duplicate expected selected physical key")}
		want[string(k)]=v;return charge(96+len(k)+len(v))
	}
	if err:=w3K3EdgeRead(s.Native,false,func(line []byte)error{
		parts,err:=w3K3EdgeArray(line,3);if err!=nil{return err}
		k:=identity(parts); tag,err:=w3K3EdgeString(parts[0]);if err!=nil{return err}
		t,ok:=typed[k];if !ok{return fmt.Errorf("missing or duplicate native typed row")};delete(typed,k)
		m,err:=w3K3ProjectionMeta(t,0);if err!=nil{return err}
		meta,ok:=m.(map[string]any);if !ok{return fmt.Errorf("native metadata is not a map")}
		switch tag {
		case "N":
			var n graph.Node
			id,err:=w3K3EdgeString(parts[1]);if err!=nil||json.Unmarshal(parts[2],&n)!=nil||id!=n.ID||n.Kind!=graph.KindContract||n.Language!="contract"||n.RepoPrefix!=""||nodes[id]{return fmt.Errorf("foreign selected native contract node")}
			nodes[id]=true;n.Meta=meta
			body,err:=json.Marshal(&n);if err!=nil||!bytes.Equal(body,parts[2]){return fmt.Errorf("native node logical/type mismatch")}
			if !private&&!terminal{return nil} // Relations may retain raw dependency seeds.
			var raw []byte
			if private { n=graph.Node{ID:id,Kind:graph.KindContract,Name:id,FilePath:n.FilePath,Language:"contract"};raw,err=encodeNode(&n) } else { raw,err=encodeNodeRecord(&n,appendContractRowMetadata) }
			if err!=nil{return err};if err:=put(pendingNodeKey(id),raw);err!=nil{return err}
			keys:=nodeIndexKeys(&n)
			if private { keys=[][]byte{keyStrings([]byte{familyFile},n.FilePath,id),keyStrings([]byte{familyRepo},n.RepoPrefix,id)} }
			for _,key:=range keys{if err:=put(key,[]byte(id));err!=nil{return err}}
		case "E":
			var e w3K3EdgeLogical
			if err:=json.Unmarshal(parts[2],&e);err!=nil{return err};e.Meta=meta;e.Confidence=math.Float64frombits(e.ConfidenceBits)
			key,err:=json.Marshal(w3K3EdgeLogicalKey(&e.Edge));if err!=nil||!bytes.Equal(key,parts[1])||!w3BPlusOwnerKind(e.Kind)||e.From==""||e.To==""||edges[string(key)]{return fmt.Errorf("foreign selected native owner edge")}
			edges[string(key)]=true
			body,err:=w3K3ProjectionEdgeBody(&e.Edge);if err!=nil||!bytes.Equal(body,parts[2]){return fmt.Errorf("native edge logical/type mismatch")}
			if !terminal{return nil}
			// The chosen owner is a real native node in this single-root graph;
			// the caller checks the independent election and Product endpoint.
			raw,err:=encodeEdgeRecord(&e.Edge,appendContractRowMetadata);if err!=nil{return err}
			id:=edgeIdentity(&e.Edge);primary:=outEdgeKey(&e.Edge,id)
			if err:=put(primary,raw);err!=nil{return err}
			for _,row:=range edgeIndexRows(&e.Edge,id,sourceOwner{repo:"",present:true},primary,raw){if err:=put(row.key,row.value);err!=nil{return err}}
		default:return fmt.Errorf("foreign native selected family")
		};return nil
	});err!=nil{return nil,err}
	if len(typed)!=0{return nil,fmt.Errorf("unused native typed rows")}
	counts:=map[string]int{"selected_nodes":len(nodes),"selected_edges":len(edges),"physical_rows":len(want)}
	// Every wanted physical key must occur with the exact typed wire bytes.
	// Reject additional owner primaries at every cut, and additional index
	// rows for selected owners, including a stale key with the right value.
	if err:=w3K3ProjectionPhysical(s.Physical,func(k []byte)bool{
		return k[0]==familyNode||(k[0]==familyEdge&&(!private||len(k)>1&&k[1]==edgeOut))||k[0]==familyFile||k[0]==familyName||k[0]==familyRepo||k[0]==familyNodeKind
	},func(k,v []byte)error{
		if expected,ok:=want[string(k)];ok{
			if !bytes.Equal(expected,v){return fmt.Errorf("wrong selected typed physical bytes")};delete(want,string(k));return nil
		}
		switch k[0]{
		case familyNode:
			if private||terminal { id,tail,err:=readKeyString(k[1:]);if err!=nil||len(tail)!=0{return fmt.Errorf("malformed N key")};if nodes[id]{return fmt.Errorf("unexpected selected node")}}
		case familyFile,familyName,familyRepo,familyNodeKind:
			if (private||terminal)&&nodes[string(v)]{return fmt.Errorf("unexpected selected node index")}
		case familyEdge:
			if len(k)<2{return fmt.Errorf("malformed mixed E key")}
			if k[1]==edgeKind && !private {
				kind,_,err:=readKeyString(k[2:]);if err!=nil{return err};if w3BPlusOwnerKind(graph.EdgeKind(kind)){return fmt.Errorf("unexpected selected owner index")};return nil
			}
			// Only pending E1 values are edge records; pending reverse values
			// are not encoded edges. At the public cut E2/E3/E4 mirror E1.
			if private&&k[1]!=edgeOut{return nil}
			if !private&&(k[1]<edgeOut||k[1]>edgeKind){return fmt.Errorf("foreign public edge family")}
			e,err:=decodeEdge(v);if err!=nil{return err}
			if w3BPlusOwnerKind(e.Kind){return fmt.Errorf("unexpected selected owner edge or index")}
		}
		return nil
	});err!=nil{return nil,err}
	if len(want)!=0{return nil,fmt.Errorf("missing selected typed physical keys: %d",len(want))}
	return counts,nil
}

var w3BPlusSpecPath=flag.String("w3-bplus-selected-spec","","absolute mixed selected typed codec descriptor")

func TestW3BPlusSelectedTypedCodecReceipt(t *testing.T){
	if *w3BPlusSpecPath==""{t.Skip("explicit mixed receipt only")}
	p:=*w3BPlusSpecPath;require.True(t,filepath.IsAbs(p))
	f,err:=os.Open(p);require.NoError(t,err);defer f.Close()
	st,err:=f.Stat();require.NoError(t,err);require.True(t,st.Mode().IsRegular()&&st.Size()<=64<<10)
	var s w3BPlusSpec;d:=json.NewDecoder(f);d.DisallowUnknownFields();require.NoError(t,d.Decode(&s))
	var extra any;require.ErrorIs(t,d.Decode(&extra),io.EOF)
	got,err:=w3BPlusSelectedCheck(s);require.NoError(t,err)
	body,err:=json.Marshal(got);require.NoError(t,err);fmt.Printf("W3_BPLUS_SELECTED_TYPED %s\n",body)
}

// Synthetic mixed graph: an independently typed native selected contract and
// owner, along with a held declaration that has no selected contract. The
// expected physical stream is produced by the ordinary wire writers.
func TestW3BPlusSelectedTypedCodec(t *testing.T) {
	root,err:=filepath.EvalSymlinks(t.TempDir());require.NoError(t,err)
	selected:=filepath.Join(root,"ORACLE-D72-SELECTED");require.NoError(t,os.Mkdir(selected,0700))
	product:=filepath.Join(root,"PRODUCT");require.NoError(t,os.Mkdir(product,0700))
	n:=&graph.Node{ID:"env::MIXED",Name:"env::MIXED",Kind:graph.KindContract,Language:"contract",FilePath:"live.go",Meta:map[string]any{"contract_meta":map[string]any{"status_codes":[]int{201}}}}
	e:=&graph.Edge{From:"live.go::Owner",To:n.ID,Kind:graph.EdgeConsumes,FilePath:"live.go",Line:3,Meta:map[string]any{"contract_owner_meta":map[string]any{"status_codes":[]int{201}}}}
	wire:=func(name string, data []byte)w3K3EdgeInput{
		p:=filepath.Join(selected,name);require.NoError(t,os.WriteFile(p,data,0600));return w3K3EdgeInput{p,fmt.Sprintf("%x",sha256.Sum256(data)),int64(len(data))}
	}
	var raw,types bytes.Buffer
	enc,te:=json.NewEncoder(&raw),json.NewEncoder(&types)
	require.NoError(t,enc.Encode([]any{"N",n.ID,n}))
	require.NoError(t,enc.Encode([]any{"E",w3K3EdgeLogicalKey(e),w3ProductEdgeValue(e)}))
	require.NoError(t,te.Encode([]any{"N",n.ID,W3ProductMetaTypes(n.Meta)}))
	require.NoError(t,te.Encode([]any{"E",w3K3EdgeLogicalKey(e),W3ProductMetaTypes(e.Meta)}))
	spec:=w3BPlusSpec{Scope:"mixed",Arm:"PRODUCT",Spill:1<<20,Cut:"publication",Native:wire("native-contracts-before-write.ndjson",raw.Bytes()),Typed:wire("native-k3-typed.ndjson",types.Bytes())}
	nraw,err:=encodeNodeRecord(n,appendContractRowMetadata);require.NoError(t,err)
	eraw,err:=encodeEdgeRecord(e,appendContractRowMetadata);require.NoError(t,err)
	rows:=[]row{{pendingNodeKey(n.ID),nraw}}
	for _,k:=range nodeIndexKeys(n){rows=append(rows,row{k,[]byte(n.ID)})}
	id:=edgeIdentity(e);primary:=outEdgeKey(e,id);rows=append(rows,row{primary,eraw})
	rows=append(rows,edgeIndexRows(e,id,sourceOwner{repo:"",present:true},primary,eraw)...)
	held:=&graph.Node{ID:"held.py::Old",Name:"Old",Kind:graph.KindFunction,FilePath:"held.py",Language:"python"}
	hraw,err:=encodeNode(held);require.NoError(t,err);rows=append(rows,row{pendingNodeKey(held.ID),hraw})
	seal:=func(rs []row)w3K3EdgeInput{
		slices.SortFunc(rs,func(a,b row)int{return bytes.Compare(a.key,b.key)})
		file:=w3K3ProjectionFixturePhysical(t,t.TempDir(),"physical.ndjson.gz",rs)
		data,err:=os.ReadFile(file.Path);require.NoError(t,err)
		path:=filepath.Join(product,"publication-physical.ndjson.gz");require.NoError(t,os.WriteFile(path,data,0600));return w3K3EdgeInput{path,fmt.Sprintf("%x",sha256.Sum256(data)),int64(len(data))}
	}
	spec.Physical=seal(rows)
	result,err:=w3BPlusSelectedCheck(spec);require.NoError(t,err);require.Equal(t,1,result["selected_nodes"]);require.Equal(t,1,result["selected_edges"])
	bad:=append([]row(nil),rows...)
	for i,r:=range bad{if bytes.Equal(r.key,primary){bad[i].value=bytes.Clone(r.value);bad[i].value[len(r.value)-1]^=1}}
	spec.Physical=seal(bad);_,err=w3BPlusSelectedCheck(spec);require.ErrorContains(t,err,"wrong selected typed physical bytes")
	spec.Scope="supported";_,err=w3BPlusSelectedCheck(spec);require.ErrorContains(t,err,"foreign mixed arm or spill")
}
