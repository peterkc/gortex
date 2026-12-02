package store_sqlite

import (
    "bufio"
    "encoding/json"
    "net/url"
    "math"
    "os"
    "path/filepath"
    "strings"
    "testing"

    "github.com/stretchr/testify/require"
    "github.com/zzet/gortex/internal/graph"
)

// Start with an empty database created by the pinned native writer. Project the
// inputs to its ordinary indexes and FTS5 virtual table, never a ranked page.
func TestW3NativeD26Profile(t *testing.T) {
    ctx := t.Context()
    dir, source := os.Getenv("W3_OUT"), os.Getenv("W3_NATIVE_DB")
    require.True(t,filepath.IsAbs(dir) && filepath.IsAbs(source))
    entries, err := os.ReadDir(dir)
    require.NoError(t,err)
    require.Empty(t,entries)
    require.Equal(t,"gortex",os.Getenv("W3_CORPUS"))
    require.Equal(t,"mixed",os.Getenv("W3_SCOPE"))
    profile := os.Getenv("W3_PROFILE")
    require.Contains(t,[]string{"full","default"},profile)
    // A sealed source, not a live WAL, is attached read-only.
    for _, suffix := range []string{"-wal","-journal"} {
        info, err := os.Stat(source+suffix)
        if !os.IsNotExist(err) { require.NoError(t,err); require.Zero(t,info.Size()) }
    }
    receipt,err:=os.ReadFile(filepath.Join(filepath.Dir(source),"native-receipt.json"))
    require.NoError(t,err)
    var input struct { Revision, Corpus, Scope, Commit string; Nodes, Edges int }
    require.NoError(t,json.Unmarshal(receipt,&input))
    require.Equal(t,"1a742a090f940dfcd9469f7bebda56352fc5edf3",input.Revision)
    require.Equal(t,"bac1db5d89d0b8fa2fa4a73628cefa98293e1e69",input.Commit)
    require.Equal(t,"gortex",input.Corpus)
    require.Equal(t,"mixed",input.Scope)
    require.Equal(t,"native.sqlite",filepath.Base(source))
    g, err := Open(filepath.Join(dir,"projected.sqlite"))
    require.NoError(t,err)
    defer func(){ require.NoError(t,g.Close()) }()
    tx,err := g.db.BeginTx(ctx,nil)
    require.NoError(t,err)
    defer tx.Rollback() // no effect after Commit
    run:=func(stmt string,args ...any){ t.Helper(); _,err:=tx.ExecContext(ctx,stmt,args...); require.NoError(t,err,stmt) }
    count:=func(stmt string) int { t.Helper(); var n int; require.NoError(t,tx.QueryRowContext(ctx,stmt).Scan(&n)); return n }
    uri:=url.URL{Scheme:"file",Path:source,RawQuery:"mode=ro&immutable=1"}
    run("ATTACH DATABASE ? AS src",uri.String())
    require.Equal(t,input.Nodes,count("SELECT count(*) FROM src.nodes"))
    require.Equal(t,input.Edges,count("SELECT count(*) FROM src.edges"))
    for _, tbl:=range []string{"nodes","edges","symbol_fts_rowid"} {
        require.Zero(t,count("SELECT count(*) FROM src."+tbl+" WHERE view_gen <> 0"))
    }
    run("CREATE TABLE w3_omitted(id TEXT PRIMARY KEY, kind TEXT NOT NULL) WITHOUT ROWID")
    if profile=="default" {
        run("INSERT INTO w3_omitted SELECT id,kind FROM src.nodes WHERE kind IN ('local','param','generic_param','closure')")
    }
    // Keep concrete dangling and unresolved IDs unless explicitly in the omitted set.
    // This does not certify any missing-target rule for the product's seal.
    selected:="from_id NOT IN (SELECT id FROM w3_omitted) AND to_id NOT IN (SELECT id FROM w3_omitted)"
    off:="0"
    if profile=="default" {off="kind IN ('defines','contains','param_of','returns','reads','writes','value_flow','arg_of','returns_to','captures','accesses_field','owns','authored','licensed_as','generated_by','co_change','motivates','semantically_related','cross_repo_motivates')"}
    // D19: off-group edges between retained endpoints still count, even when hidden in traversal.
    run("CREATE TABLE w3_adjacency(direction TEXT, node_id TEXT, kind TEXT, n INTEGER, PRIMARY KEY(direction,node_id,kind)) WITHOUT ROWID")
    for _, end:=range [][2]string{{"out","from_id"},{"in","to_id"}} {
        run("INSERT INTO w3_adjacency SELECT ?,"+end[1]+",kind,count(*) FROM src.edges WHERE "+selected+" GROUP BY "+end[1]+",kind",end[0])
    }
    for _,item:=range [][2]string{{"nodes","id NOT IN (SELECT id FROM w3_omitted)"},{"edges",selected+" AND NOT ("+off+")"},{"symbol_fts_rowid","node_id NOT IN (SELECT id FROM w3_omitted)"}} {
        cols,err:=nonGeneratedColumns(tx,item[0]); require.NoError(t,err); require.NotEmpty(t,cols)
        names:=strings.Join(cols,",")
        run("INSERT INTO main."+item[0]+" ("+names+") SELECT "+names+" FROM src."+item[0]+" WHERE "+item[1])
    }
    mismatch:=count("SELECT count(*) FROM src.symbol_fts f LEFT JOIN src.symbol_fts_rowid m ON m.fts_rowid=f.rowid WHERE m.node_id IS NOT f.node_id OR m.repo_prefix IS NOT f.repo_prefix")
    sourceFTS,sourceIDs:=count("SELECT count(*) FROM src.symbol_fts"),count("SELECT count(*) FROM src.symbol_fts_rowid")
    kinds:=map[string]int{}
    for _,kind:=range []string{"local","param","generic_param","closure"} {
        kinds[kind]=count("SELECT count(*) FROM src.nodes WHERE kind = '"+kind+"'")
    }
    custody,err:=json.Marshal(map[string]any{"four_kind_counts":kinds,"source_fts":sourceFTS,"source_fts_rowids":sourceIDs,"source_owner_mismatches":mismatch}); require.NoError(t,err)
    require.NoError(t,os.WriteFile(filepath.Join(dir,"profile-source-custody.json"), append(custody,'\n'), 0o600))
    require.Zero(t,mismatch)
    require.Equal(t,sourceFTS,sourceIDs)
    run("INSERT INTO main.symbol_fts(rowid,node_id,repo_prefix,tokens) SELECT rowid,node_id,repo_prefix,tokens FROM src.symbol_fts WHERE node_id NOT IN (SELECT id FROM w3_omitted) ORDER BY rowid")
    require.Equal(t,count("SELECT count(*) FROM main.symbol_fts"),count("SELECT count(*) FROM main.symbol_fts_rowid"))
    require.NoError(t,tx.Commit())
    require.NoError(t,g.W3ProfileRank(ctx))
    // Durable full native rows. Numeric confidence is excluded from the graph
    // JSON by the native type; the sidecar retains it under the same edge key.
    open:=func(name string) *bufio.Writer {
        f,err:=os.OpenFile(filepath.Join(dir,name),os.O_CREATE|os.O_EXCL|os.O_WRONLY,0600); require.NoError(t,err)
        w:=bufio.NewWriterSize(f,128<<10)
        t.Cleanup(func(){ require.NoError(t,w.Flush()); require.NoError(t,f.Close()) }); return w
    }
    rows:=json.NewEncoder(open("publication.ndjson")); confidence:=json.NewEncoder(open("edge-confidence.ndjson"))
    nodes,edges:=0,0
    require.NoError(t,g.W3ProjectionVisit(func(n *graph.Node){
        nodes++; require.NoError(t,rows.Encode([3]any{"N",n.ID,n}))
    },func(e *graph.Edge){
        edges++; key:=[5]any{e.From,e.Kind,e.To,e.FilePath,e.Line}
        require.NoError(t,rows.Encode([3]any{"E",key,struct { *graph.Edge; ConfidenceBits uint64 `json:"confidence_bits"` }{e,math.Float64bits(e.Confidence)}})); require.NoError(t,confidence.Encode([3]any{"confidence",key,e.Confidence}))
    }))
    require.Equal(t,g.NodeCount(),nodes); require.Equal(t,g.EdgeCount(),edges)
    stats,err:=g.SymbolFTSStats(ctx); require.NoError(t,err)
    require.NoError(t,json.NewEncoder(open("profile-source.ndjson")).Encode(map[string]any{"native_receipt":json.RawMessage(receipt),"db":source,"profile":profile,"fts":stats,"nodes":nodes,"edges":edges}))
    require.NoError(t,g.CheckpointWAL())
    t.Logf("projected %s rows: %d nodes, %d edges, %d FTS documents",profile,nodes,edges,stats.Rows)
}
