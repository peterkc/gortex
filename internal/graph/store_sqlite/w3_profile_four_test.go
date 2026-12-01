package store_sqlite

import (
    "encoding/json"
    "os"
    "path/filepath"
    "strings"
    "testing"

    "github.com/stretchr/testify/require"
    "github.com/zzet/gortex/internal/graph"
)

// Match the explicitly selected inputs of TestRebuildSearchStageMatchesLegacySeal,
// but run this SQLite writer and reader from the pinned native export.
func TestW3NativeFourKindRank(t *testing.T) {
    out,profile:=os.Getenv("W3_OUT"),os.Getenv("W3_PROFILE")
    require.True(t,filepath.IsAbs(out)); entries,err:=os.ReadDir(out); require.NoError(t,err); require.Empty(t,entries)
    require.Contains(t,[]string{"default","full"},profile)
    g,err:=Open(filepath.Join(out,"projected.sqlite")); require.NoError(t,err); defer func(){require.NoError(t,g.Close())}()
    evidence,err:=os.OpenFile(filepath.Join(out,"profile-input.ndjson"),os.O_WRONLY|os.O_EXCL|os.O_CREATE,0600);require.NoError(t,err); defer func(){require.NoError(t,evidence.Close())}()
    enc:=json.NewEncoder(evidence)
    add:=func(n *graph.Node,tokens string,selected bool){
        t.Helper(); require.NoError(t,enc.Encode([3]any{"doc-input",n.ID,map[string]any{"node":n,"tokens":tokens,"selected":selected}}))
        if selected { require.NoError(t,g.AddBatchChecked([]*graph.Node{n},nil)); require.NoError(t,g.UpsertSymbolFTS(n.ID,tokens)) }
    }
    const path="new/src.py"
    decl:=func(name,id string,k graph.NodeKind)*graph.Node{return &graph.Node{ID:path+"::"+id, Name:name,Kind:k,FilePath:path,Language:"python",RepoPrefix:"new"}}
    add(&graph.Node{ID:"external-call::dep::example.org/lib",Name:"Lib",Kind:graph.KindModule},"lib",true)
    add(decl("Retained","Retained",graph.KindFunction),"ctx path ctx",true)
    add(decl("NoTerms","NoTerms",graph.KindFunction),"...",true)
    for i,k:=range []graph.NodeKind{graph.KindLocal,graph.KindParam,graph.KindGenericParam,graph.KindClosure}{
        add(decl("ctx",string(k),k),strings.TrimSpace(strings.Repeat("ctx ",i+4)),profile=="full")
    }
    require.NoError(t,g.W3ProfileRank(t.Context())); require.NoError(t,g.CheckpointWAL())
}
