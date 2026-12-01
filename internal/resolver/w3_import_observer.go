// W3 local-only evidence overlay, never part of the product checkout.
package resolver

import (
    "encoding/json"
    "errors"
    "os"
    "path/filepath"

    "github.com/zzet/gortex/internal/graph"
    "github.com/zzet/gortex/internal/pathkey"
)

func w3AC54ImportSite(e *graph.Edge, caller, event, selected, deferred, cause string) (err error) {
    if os.Getenv("W3_PRODUCT_CHILD") != "1" || os.Getenv("W3_R51_CALIBRATION") == "off" { return nil }
    f, err := os.OpenFile(filepath.Join(os.Getenv("W3_OUT"), "ac54-import-sites.ndjson"), os.O_CREATE|os.O_WRONLY|os.O_APPEND, 0600)
    if err != nil { return err }
    defer func(){ err = errors.Join(err, f.Close()) }()
    return json.NewEncoder(f).Encode(map[string]any{"file":pathkey.Normalize(caller), "event":event,
        "key":[]any{e.From, e.Kind, e.To, e.FilePath, e.Line},
        "selected":selected, "deferred":deferred, "cause":cause})
}
