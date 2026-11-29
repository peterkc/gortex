package store_pebble
import (
 "bufio"
 "context"
 "encoding/binary"
 "fmt"
 "os"
 "github.com/zzet/gortex/internal/graph"
)
func (s *Snapshot) B1ProofPathHits(ctx context.Context, q string, repos, paths []string, limit int) ([]graph.SymbolHit,error) {
 return s.search(ctx,q,repos,paths,limit)
}
func (b *BuildStore) B1ProofDump(ctx context.Context, path string) error {
 fmt.Printf("W1PEBBLE head=%s\npending=%s\n", b.db.Metrics(),b.pending.Metrics())
 f, err := os.Create(path)
 if err != nil { return err }
 defer f.Close()
 w := bufio.NewWriter(f)
 counts := map[string]int{}
 var rows, size int
 err = pendingVisit(ctx,b.db,[]byte{familySymbol},func(r row) error {
  rows++; size += len(r.key)+len(r.value)
  for _, name := range []string{"doc","post","exact","stats","prefix-df","term"} {
   prefix := searchKey(name)
   if len(r.key)>=len(prefix) && string(r.key[:len(prefix)])==string(prefix) { counts[name]++; break }
  }
  if err := binary.Write(w,binary.BigEndian,uint64(len(r.key))); err != nil {return err}
  if _,err := w.Write(r.key); err != nil {return err}
  if err := binary.Write(w,binary.BigEndian,uint64(len(r.value))); err != nil {return err}
  _,err := w.Write(r.value); return err
 })
 if err != nil {return err}
 if err := w.Flush(); err != nil {return err}
 if err := f.Sync(); err != nil {return err}
 if counts["doc"] == 0 || counts["term"] == 0 {return fmt.Errorf("unexpected search family counts %v",counts)}
 fmt.Printf("W1SEARCH rows=%d logical_bytes=%d counts=%v\n",rows,size,counts)
 return f.Close()
}
