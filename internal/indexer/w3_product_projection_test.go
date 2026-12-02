// W3 disposable export instrumentation. Never copy to the product branch.
package indexer

import (
	"bytes"
	"context"
	"crypto/sha256"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strconv"
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/require"
	"github.com/zzet/gortex/internal/config"
	"github.com/zzet/gortex/internal/graph"
	"github.com/zzet/gortex/internal/graph/store_pebble"
	"github.com/zzet/gortex/internal/indexer/source"
	"github.com/zzet/gortex/internal/parser"
	"github.com/zzet/gortex/internal/parser/languages"
	"go.uber.org/zap"
)

type w3ProductManifest struct {
	Commit string `json:"commit"`
	Scope string `json:"scope"`
	Corpus string `json:"corpus"`
	Files map[string]string `json:"files"`
}

func w3ProductLink() (store_pebble.RebuildLinkOptions,error) {
	v,err:=strconv.Atoi(os.Getenv("W3_SPILL_BYTES"))
	if err!=nil || (v!=1 && v!=1<<20) {
		return store_pebble.RebuildLinkOptions{},fmt.Errorf("W3_SPILL_BYTES must be 1 or 1048576")
	}
	return store_pebble.RebuildLinkOptions{SpillBytes:v},nil
}

func TestW3ProductProjection(t *testing.T) {
	w3ProductProjection(t, false)
}

func w3ProductProjection(t *testing.T, minicorpus bool) {
	t.Helper()
	root,out,mfile:=os.Getenv("W3_ROOT"),os.Getenv("W3_OUT"),os.Getenv("W3_MANIFEST")
	for _,p:=range []string{root,out,mfile} {
		require.True(t,filepath.IsAbs(p) && filepath.Clean(p)==p,"invalid W3 path %q",p)
	}
	require.NotEqual(t,root,out)
	require.False(t,strings.HasPrefix(out,root+string(os.PathSeparator)))
	entries,err:=os.ReadDir(out)
	require.NoError(t,err)
	require.Empty(t,entries,"W3_OUT must already exist and be empty")
	corpus,scope:=os.Getenv("W3_CORPUS"),os.Getenv("W3_SCOPE")
	if minicorpus {
		require.Equal(t, w3R53MiniCorpus, corpus)
		require.Equal(t, "supported", scope)
	} else {
		require.Contains(t,[]string{"gortex","gh-stack","prime-agent"},corpus)
		require.Contains(t,[]string{"supported","mixed"},scope)
	}
	profile:=store_pebble.Profile(os.Getenv("W3_PROFILE"))
	require.Contains(t,[]store_pebble.Profile{store_pebble.FullProfile,store_pebble.DefaultProfile},profile)
	_,err=w3ProductLink()
	require.NoError(t,err)
	raw,err:=os.ReadFile(mfile)
	require.NoError(t,err)
	var manifest w3ProductManifest
	require.NoError(t,json.Unmarshal(raw,&manifest))
	require.Equal(t,scope,manifest.Scope)
	require.Equal(t,corpus,manifest.Corpus)
	require.NotEmpty(t,manifest.Commit)
	require.NotEmpty(t,manifest.Files)
	deadline,ok:=t.Deadline()
	require.True(t,ok)
	ctx,cancel:=context.WithDeadline(t.Context(),deadline.Add(-30*time.Second))
	defer cancel()
	require.NoError(t,w3ProductCheckTree(ctx,root,manifest.Files))
	cfg:=config.Default().Index
	if _,ok:=manifest.Files[".gortex.yaml"];ok {
		loaded,err:=config.Load(filepath.Join(root,".gortex.yaml"))
		require.NoError(t,err)
		cfg=loaded.Index
	} else if minicorpus {
		cfg.Workers = 2
		cfg.SkipUntrackedAssets = false
	}
	reg:=parser.NewRegistry()
	logger:=zap.NewNop()
	languages.RegisterAll(reg)
	languages.RegisterCustomGrammars(reg,cfg.Grammars,logger)
	languages.RegisterExtractorPlugins(reg,cfg.ExtractorPlugins,logger)
	languages.RegisterFallbackChunkers(reg,cfg.FallbackChunkers,logger)
	idx:=New(graph.New(),reg,cfg,logger)
	t.Cleanup(idx.Close)
	require.NoError(t,idx.checkRebuildProvidersOff())
	src,err:=source.NewFilesystemSource(root)
	require.NoError(t,err)
	defer func(){require.NoError(t,src.Close())}()
	// The D26 supported root is a checked manifest projection without Git metadata.
	gitCheckout:=!minicorpus && (corpus!="gortex" || scope!="supported")
	if !gitCheckout && !minicorpus {
		require.Equal(t,"68a6a518de43eb6c315fd06dccbc5ca5e0be2d5bf22f3cd4737ac7140f565022",fmt.Sprintf("%x",sha256.Sum256(raw)),"D26 supported held selection requires the exact frozen manifest")
	}
	require.NoError(t,checkRebuildGitWorktreeRoot(src.FrozenRoot()))
	if !gitCheckout {
		_,err:=src.FrozenRoot().Lstat(".git")
		require.ErrorIs(t,err,fs.ErrNotExist,"supported projection root must not contain a Git marker")
	}
	idx.SetRootPath(root)
	idx.SetContentSource(src)
	// Same W2 diagnostic recipe seeds, with the current product project-recipe
	// binding and effective external-call policy. No provider or live fixture.
	parseDir := os.Getenv("W3_HISTORY_PARSE_DIR")
	if parseDir == "" {
		parseDir = t.TempDir()
	} else {
		require.True(t, filepath.IsAbs(parseDir))
		require.Equal(t, filepath.Base(parseDir), "parse-history")
		require.NoError(t, os.MkdirAll(parseDir, 0o700))
	}
	req:=rebuildBuildRequest{
		Root:root,ParseDir:parseDir,ParseLimit:64<<20,Incarnation:rebuildTestIncarnation,
		Policy:freezeRebuildParsePolicy(root,cfg),Recipes:make(map[string]rebuildDigest),
		Bounds:rebuildTransformBounds{CaptureBytes:1<<20,FileBytes:64<<20},
		Witness:store_pebble.Witness{Recipe:store_pebble.HeadDigest(sha256.Sum256([]byte("t180-h85-diagnostic"))),Profile:profile,Stage:store_pebble.StageManifest},
	}
	for _,lang:=range reg.SupportedLanguages() {
		req.Recipes[lang]=rebuildDigest(sha256.Sum256([]byte("t180-h85-extractor:"+lang)))
	}
	require.NoError(t,idx.freezeRebuildBuildConfig(&req))
	headDir:=filepath.Join(t.TempDir(),"head")
	h,err:=store_pebble.OpenHead(headDir,req.Incarnation,profile)
	require.NoError(t,err)
	defer func(){require.NoError(t,h.Close())}()
	exe,err:=os.Executable()
	require.NoError(t,err)
	gate:=idx.newContentAdmissionGate()
	order:=store_pebble.CoreStages()
	var actual []store_pebble.Stage
	var pinned *store_pebble.Snapshot
	var k3PinnedBefore []byte
	var d72Coverage []map[string]any
	k3Supported := corpus == "gortex" && scope == "supported"
	defer func(){if pinned!=nil { require.NoError(t,pinned.Close()) }}()
	started:=time.Now()
	err=withRebuildCheckoutBuildInputs(ctx,t.TempDir(),src,req,idx.excludeMatcher(),gitCheckout,
		func(key string,mode fs.FileMode,member rebuildGitMember,raw *int64,emit func(rebuildSidecarRow)error)(rebuildCheckoutLeaf,error){
			return idx.freezeRebuildCheckoutLeaf(ctx,src.FrozenRoot(),key,mode,member,gate,int64(req.Bounds.FileBytes),raw,emit)
		},func(epoch rebuildCheckoutInputs,raw *int64,emit func(rebuildSidecarRow)error)(string,error){
			if err := store_pebble.W3ProductRows("root-lock-observations.ndjson", false, func(enc *json.Encoder) error {
				for _, name := range []string{"package-lock.json", "yarn.lock", "pnpm-lock.yaml"} {
					if obs, ok := epoch.rootLockObservations[name]; ok {
						if !obs.moduleLockOnly || obs.Info() == nil || obs.Path() != name {
							if err := enc.Encode([]any{"invalid-root-lock", name, map[string]any{"path":obs.Path(), "module_lock_only":obs.moduleLockOnly, "has_info":obs.Info()!=nil}}); err != nil { return err }
							return fmt.Errorf("invalid root lock observation %q", name)
						}
						if err := enc.Encode([]any{"root-lock-prefix", name, fmt.Sprintf("%x", obs.prefixDigest), obs.Info().Size()}); err != nil { return err }
					}
				}
				return nil
			}); err != nil { return "", err }
			return captureRebuildCheckoutFacts(ctx,src,epoch,true,cfg.Coverage.IsEnabled("modules"),raw,emit)
		},func(lease string,bound rebuildBuildRequest,inputs []rebuildInput)error{
			if !bound.ProvidersOff || bound.SkipPlaceholderSources { return errors.New("incorrect W3 product input settings") }
			if err:=store_pebble.W3ProductRows("product-input.ndjson",false,func(enc *json.Encoder)error{
				return enc.Encode(map[string]any{"corpus":corpus,"scope":scope,"commit":manifest.Commit,"manifest_sha256":fmt.Sprintf("%x",sha256.Sum256(raw)),"receiver_capture_version":rebuildBuiltinReceiverCaptureVersion,"config":cfg,"request":bound,"admitted":len(inputs)})
			});err!=nil{return err}
			if err:=store_pebble.W3ProductRows("owner-inputs.ndjson",false,func(enc *json.Encoder)error{
				for _,in:=range inputs {
					digest,ok:=manifest.Files[in.Path]
					if !ok{return fmt.Errorf("admitted undeclared path %q",in.Path)}
					if err:=enc.Encode(map[string]any{"input":in,"sha256":digest});err!=nil{return err}
				}
				return nil
			});err!=nil{return err}
			if err:=store_pebble.W3ProductRows("frozen-inputs.ndjson.gz",true,func(enc *json.Encoder)error{
				return visitRebuildInputSidecar(ctx,lease,rebuildDigest(bound.Witness.FrozenInputs),func(row rebuildSidecarRow)error{return enc.Encode(row)})
			});err!=nil{return err}
			if raw := os.Getenv("W3_ARRIVAL"); raw != "" {
				seed, err := strconv.ParseUint(raw, 10, 64)
				if err != nil || seed > 4 { return fmt.Errorf("invalid arrival seed %q",raw) }
				rng := rand.New(rand.NewPCG(seed, 0x5733415252495641))
				rng.Shuffle(len(inputs), func(i,j int) { inputs[i], inputs[j] = inputs[j], inputs[i] })
				if err := store_pebble.W3ProductRows("arrival.ndjson", false, func(enc *json.Encoder) error {
					for i,in := range inputs {
						if err := enc.Encode([]any{"arrival", i, in.Path}); err != nil { return err }
					}
					return nil
				}); err != nil { return err }
			}
			t.Setenv("W3_PRODUCT_CHILD","1")
			defer os.Unsetenv("W3_PRODUCT_CHILD")
			return runRebuildBuild(ctx,exe,[]string{"-test.run=^TestW3ProductProjectionChild$","--"},lease,headDir,bound,cfg,inputs,
				func(ctx context.Context,tables store_pebble.StageTables)error{
					if _,err:=h.PublishStage(ctx,tables);err!=nil{return err}
					s:=h.OpenSnapshot()
					defer s.Close()
					w,err:=s.Publication()
					if err!=nil{return err}
					if w.Stage!=tables.Witness.Stage{return fmt.Errorf("published stage %s != offered %s",w.Stage,tables.Witness.Stage)}
					if k3Supported && (w.Stage == store_pebble.StageRelations || w.Stage == store_pebble.StageContracts || w.Stage == store_pebble.StageSearch) {
						row, err := s.W3K3PublicationCoverage(ctx)
						if err != nil { return err }
						d72Coverage = append(d72Coverage, row)
					}
					if w.Stage==store_pebble.StageRelations {
						pinned=h.OpenSnapshot()
						var pending *store_pebble.ErrStagePending
						if err:=pinned.RequireStage(store_pebble.StageContracts);!errors.As(err,&pending){return fmt.Errorf("pre-contract stage check: %v",err)}
						if k3Supported {
							k3PinnedBefore, err = pinned.W3K3PinnedWitness()
							if err != nil { return err }
						}
					}
					tag:="published-"+w.Stage.String()
					if w.Stage==store_pebble.StageSearch{tag="publication"}
					if err:=s.W3ProductPublished(ctx,tag);err!=nil{return err}
					if err:=store_pebble.W3ProductRows(tag+"-witness.ndjson",false,func(enc *json.Encoder)error{return enc.Encode(w)});err!=nil{return err}
					actual=append(actual,w.Stage)
					return s.ReadError()
				})
		})
	require.NoError(t,err)
	require.Equal(t,order[:],actual)
	require.NotNil(t,pinned)
	var pending *store_pebble.ErrStagePending
	require.ErrorAs(t,pinned.RequireStage(store_pebble.StageContracts),&pending)
	s:=h.OpenSnapshot()
	defer func(){require.NoError(t,s.Close())}()
	require.NoError(t,s.RequireStage(store_pebble.StageContracts))
	require.NoError(t,s.RequireStage(store_pebble.StageSearch))
	if k3Supported {
		require.NoError(t, store_pebble.W3K3WritePublication(ctx, pinned, s, k3PinnedBefore))
		require.Len(t, d72Coverage, 3)
		require.NoError(t, store_pebble.W3ProductRows("d72-coverage.ndjson", false, func(enc *json.Encoder) error {
			for _, row := range d72Coverage {
				if err := enc.Encode(row); err != nil { return err }
			}
			return nil
		}))
	}
	if os.Getenv("W3_PROFILE_QUERIES") != "" { require.NoError(t,s.W3ProfileRank(ctx)); require.NoError(t,s.W3ProfileFamilies(ctx)); require.NoError(t,s.ReadError()) }
	w3C5ProductRank(t, s)
	require.NoError(t,w3ProductCheckTree(ctx,root,manifest.Files))
    require.NoError(t,store_pebble.W3ProductRows("stream-digests.ndjson",false,func(enc *json.Encoder)error{
        for _,name:=range []string{"accepted-inputs.ndjson","parse-receipts.ndjson","source-extraction-events.ndjson"}{
            f,err:=os.Open(filepath.Join(out,name))
            if errors.Is(err, os.ErrNotExist) {
                if err:=enc.Encode(map[string]any{"file":name,"present":false,"bytes":0}); err!=nil{return err}
                continue
            }
            if err!=nil{return err}
            hash:=sha256.New()
            n,err:=io.Copy(hash,f)
            if err=errors.Join(err,f.Close());err!=nil{return err}
            if err:=enc.Encode(map[string]any{"file":name,"present":true,"bytes":n,"sha256":fmt.Sprintf("%x",hash.Sum(nil))});err!=nil{return err}
        }
        return nil
    }))
    require.NoError(t,store_pebble.W3ProductRows("product-complete.ndjson",false,func(enc *json.Encoder)error{
		return enc.Encode(map[string]any{"stages":actual,"owner_elapsed_ns":time.Since(started).Nanoseconds(),"complete":true})
	}))
}

func w3ProductCheckTree(ctx context.Context,root string,files map[string]string)error {
	dirs:=map[string]bool{".":true}
	for rel:=range files {
		if !fs.ValidPath(rel)||rel=="." {return fmt.Errorf("invalid bound path %q",rel)}
		for d:=filepath.Dir(rel);!dirs[d];d=filepath.Dir(d){dirs[d]=true}
	}
	seen:=0
	err:=filepath.WalkDir(root,func(p string,item fs.DirEntry,err error)error{
		if err!=nil{return err}
		if err:=ctx.Err();err!=nil{return err}
		rel,err:=filepath.Rel(root,p)
		if err!=nil{return err}
		if rel==".git"&&item.IsDir(){return filepath.SkipDir}
		if item.IsDir()&&dirs[rel]{return nil}
		want,ok:=files[rel]
		if !ok||!item.Type().IsRegular(){return fmt.Errorf("undeclared or non-regular corpus entry %q",rel)}
		b,err:=os.ReadFile(p)
		if err!=nil{return err}
		if fmt.Sprintf("%x",sha256.Sum256(b))!=want{return fmt.Errorf("corpus bytes differ: %q",rel)}
		seen++
		return nil
	})
	if err!=nil{return err}
	if seen!=len(files){return fmt.Errorf("corpus files seen %d != bound %d",seen,len(files))}
	return nil
}

// Child stdout is the actual worker protocol. Send diagnostics only to stderr.
func TestW3ProductProjectionChild(t *testing.T) {
	if os.Getenv("W3_PRODUCT_CHILD")!="1" {t.Skip("W3 isolated child only")}
	link,err:=w3ProductLink()
	if err!=nil {fmt.Fprintln(os.Stderr,err);os.Exit(1)}
	cfg:=zap.NewProductionConfig()
	cfg.Level=zap.NewAtomicLevelAt(zap.DebugLevel)
	logger,err:=cfg.Build()
	if err!=nil {fmt.Fprintln(os.Stderr,err);os.Exit(1)}
	var guard *store_pebble.W3R53ProductGuardTrace
	if os.Getenv("W3_R53_PRODUCT_GUARD") == "1" && os.Getenv("W3_CORPUS") == w3R53MiniCorpus {
		guard, err = store_pebble.W3R53StartProductGuardTrace()
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	if err:=RunRebuildBuildWorker(t.Context(),os.Args[len(os.Args)-1],os.Stdin,os.Stdout,logger,link);err!=nil{
		fmt.Fprintln(os.Stderr,err);os.Exit(1)
	}
	if guard != nil {
		rows, err := guard.Finish()
		if err == nil {
			err = store_pebble.W3ProductRows(store_pebble.W3R53ProductGuardFile, false, func(enc *json.Encoder) error {
				return enc.Encode(json.RawMessage(rows))
			})
		}
		if err == nil {
			err = w3R53WriteProductCandidates(guard)
		}
		if err != nil {
			fmt.Fprintln(os.Stderr, err)
			os.Exit(1)
		}
	}
	os.Exit(0)
}

const w3R53ProductCandidateSchema = "w3-r53-product-candidates/v1"

type w3R53ProductCandidateEnvelope struct {
	Schema      string          `json:"schema"`
	Fixture     string          `json:"fixture"`
	ManifestSHA string          `json:"manifest_sha256"`
	Rows        json.RawMessage `json:"rows"`
}

func w3R53WriteProductCandidates(trace *store_pebble.W3R53ProductGuardTrace) error {
	rows, err := trace.Candidates()
	if err != nil {
		return err
	}
	manifest, err := os.ReadFile(os.Getenv("W3_MANIFEST"))
	if err != nil {
		return err
	}
	evidence := w3R53ProductCandidateEnvelope{w3R53ProductCandidateSchema, "nestjs", fmt.Sprintf("%x", sha256.Sum256(manifest)), rows}
	return store_pebble.W3ProductRows(store_pebble.W3R53ProductCandidatesFile, false, func(enc *json.Encoder) error {
		return enc.Encode(evidence)
	})
}

func w3R53LogProductCandidates(t *testing.T, out, fixture, manifestSHA string) {
	t.Helper()
	f, err := os.Open(filepath.Join(out, store_pebble.W3R53ProductCandidatesFile))
	require.NoError(t, err)
	defer func() { require.NoError(t, f.Close()) }()
	data, err := io.ReadAll(io.LimitReader(f, store_pebble.W3R53ProductCandidatesMaxBytes+1))
	require.NoError(t, err)
	require.LessOrEqual(t, len(data), store_pebble.W3R53ProductCandidatesMaxBytes)
	var envelope w3R53ProductCandidateEnvelope
	require.NoError(t, json.Unmarshal(data, &envelope))
	require.Equal(t, w3R53ProductCandidateSchema, envelope.Schema)
	require.Equal(t, fixture, envelope.Fixture)
	require.Equal(t, manifestSHA, envelope.ManifestSHA)
	var rows []json.RawMessage
	require.NoError(t, json.Unmarshal(envelope.Rows, &rows))
	require.NotNil(t, rows)
	fmt.Printf("R53_MINICORPUS_PRODUCT_CANDIDATES %s\n", bytes.TrimSpace(data))
}

func w3R53LogProductGuard(t *testing.T, out, fixture, manifestSHA string) {
	t.Helper()
	f, err := os.Open(filepath.Join(out, store_pebble.W3R53ProductGuardFile))
	require.NoError(t, err)
	defer func() { require.NoError(t, f.Close()) }()
	rows, err := io.ReadAll(io.LimitReader(f, store_pebble.W3R53ProductGuardMaxBytes+1))
	require.NoError(t, err)
	require.LessOrEqual(t, len(rows), store_pebble.W3R53ProductGuardMaxBytes)
	evidence, err := json.Marshal(struct {
		Schema      string          `json:"schema"`
		Fixture     string          `json:"fixture"`
		ManifestSHA string          `json:"manifest_sha256"`
		Rows        json.RawMessage `json:"rows"`
	}{"w3-r53-product-guard-trace/v1", fixture, manifestSHA, rows})
	require.NoError(t, err)
	fmt.Printf("R53_MINICORPUS_PRODUCT_GUARD %s\n", evidence)
}
