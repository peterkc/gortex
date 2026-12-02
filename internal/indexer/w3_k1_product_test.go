// Disposable CI overlay recorder. Never land.
package indexer

import (
	"bytes"
	"compress/gzip"
	"context"
	"crypto/sha256"
	"encoding/base64"
	"encoding/json"
	"errors"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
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

func TestW3K1Product(t *testing.T) {
	root, manifest := w3R53MiniFixture(t, "k1-occurrence")
	out, err := filepath.EvalSymlinks(t.TempDir())
	require.NoError(t, err)
	raw, err := os.ReadFile(manifest)
	require.NoError(t, err)
	require.Equal(t, "2f8ccae5b1802f82ee2cfa63d37de0f510bca2b93019296ffe4a886c30daf50d", fmt.Sprintf("%x", sha256.Sum256(raw)))
	t.Setenv("W3_K1_OUT", out)
	t.Setenv("W3_K1_CHILD", "")
	// Capture original output even if a real worker rejects an occurrence.
	defer w3K1Export(t,out)
	w3ProductProjection(t,root,out,manifest)
}

func w3K1Export(t *testing.T, out string) {
	t.Helper()
	files, err := os.ReadDir(out)
	require.NoError(t, err)
	for _, f := range files {
		b, err := os.ReadFile(filepath.Join(out,f.Name()))
		require.NoError(t,err)
		var zipped bytes.Buffer
		z:=gzip.NewWriter(&zipped)
		_,err=z.Write(b)
		require.NoError(t,err)
		require.NoError(t,z.Close())
		encoded:=base64.StdEncoding.EncodeToString(zipped.Bytes())
		t.Logf("K1_PRODUCT_STREAM %s bytes=%d rows=%d sha256=%x gzip_bytes=%d",f.Name(),len(b),bytes.Count(b,[]byte{'\n'}),sha256.Sum256(b),zipped.Len())
		for i:=0;i<len(encoded);i+=2048 {
			t.Logf("K1_PRODUCT_CHUNK %s %d %s",f.Name(),i/2048,encoded[i:min(i+2048,len(encoded))])
		}
	}
}

func w3ProductProjection(t *testing.T,root,out,mfile string) {
	t.Helper()
	for _,p:=range []string{root,out,mfile} {
		require.True(t,filepath.IsAbs(p) && filepath.Clean(p)==p,"invalid W3 path %q",p)
	}
	require.False(t,strings.HasPrefix(out,root+string(os.PathSeparator)))
	entries,err:=os.ReadDir(out)
	require.NoError(t,err)
	require.Empty(t,entries)
	corpus,scope:=w3R53MiniCorpus,"supported"
	profile:=store_pebble.FullProfile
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
	cfg.Workers = 2
	cfg.SkipUntrackedAssets = false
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
	gitCheckout:=false
	require.NoError(t,checkRebuildGitWorktreeRoot(src.FrozenRoot()))
	_,err=src.FrozenRoot().Lstat(".git")
	require.ErrorIs(t,err,fs.ErrNotExist)
	idx.SetRootPath(root)
	idx.SetContentSource(src)
	// Same W2 diagnostic recipe seeds, with the current product project-recipe
	// binding and effective external-call policy. No provider or live fixture.
	parseDir := t.TempDir()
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
	err=withRebuildCheckoutBuildInputs(ctx,t.TempDir(),src,req,idx.excludeMatcher(),gitCheckout,
		func(key string,mode fs.FileMode,member rebuildGitMember,raw *int64,emit func(rebuildSidecarRow)error)(rebuildCheckoutLeaf,error){
			return idx.freezeRebuildCheckoutLeaf(ctx,src.FrozenRoot(),key,mode,member,gate,int64(req.Bounds.FileBytes),raw,emit)
		},func(epoch rebuildCheckoutInputs,raw *int64,emit func(rebuildSidecarRow)error)(string,error){
			return captureRebuildCheckoutFacts(ctx,src,epoch,true,cfg.Coverage.IsEnabled("modules"),raw,emit)
		},func(lease string,bound rebuildBuildRequest,inputs []rebuildInput)error{
			if !bound.ProvidersOff || bound.SkipPlaceholderSources { return errors.New("incorrect W3 product input settings") }
			f,err:=os.OpenFile(filepath.Join(out,"k1-owner-inputs.ndjson"),os.O_CREATE|os.O_EXCL|os.O_WRONLY,0600)
			if err!=nil{return err}
			enc:=json.NewEncoder(f)
			if err:=enc.Encode(map[string]any{"corpus":corpus,"scope":scope,"fixture_manifest_sha256":fmt.Sprintf("%x",sha256.Sum256(raw)),"request":bound,"route":"product-rebuild","config":cfg});err!=nil{f.Close();return err}
			for _,in:=range inputs {
				digest,ok:=manifest.Files[in.Path]
				if !ok{f.Close();return fmt.Errorf("admitted undeclared path %q",in.Path)}
				if err:=enc.Encode(map[string]any{"input":in,"sha256":digest});err!=nil{f.Close();return err}
			}
			if err:=f.Close();err!=nil{return err}
			t.Setenv("W3_K1_CHILD","1")
			defer os.Unsetenv("W3_K1_CHILD")
			return runRebuildBuild(ctx,exe,[]string{"-test.run=^TestW3K1ProductChild$","--"},lease,headDir,bound,cfg,inputs,
				func(ctx context.Context,tables store_pebble.StageTables)error{
					if _,err:=h.PublishStage(ctx,tables);err!=nil{return err}
					s:=h.OpenSnapshot()
					defer s.Close()
					w,err:=s.Publication()
					if err!=nil{return err}
					if w.Stage!=tables.Witness.Stage{return fmt.Errorf("published stage %s != offered %s",w.Stage,tables.Witness.Stage)}
					if err:=s.W3K1Published(ctx,out,w.Stage.String());err!=nil{return err}
					actual=append(actual,w.Stage)
					return s.ReadError()
				})
		})
	require.NoError(t,err)
	require.Equal(t,order[:],actual)
	require.NoError(t,w3ProductCheckTree(ctx,root,manifest.Files))
	t.Log("K1_PRODUCT_COMPLETE: exact fixture recorder only; no parity credit")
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
func TestW3K1ProductChild(t *testing.T) {
	if os.Getenv("W3_K1_CHILD")!="1" {t.Skip("K1 isolated child only")}
	store_pebble.W3K1Start(os.Getenv("W3_K1_OUT"))
	link:=store_pebble.RebuildLinkOptions{SpillBytes:1<<20}
	cfg:=zap.NewProductionConfig()
	cfg.Level=zap.NewAtomicLevelAt(zap.DebugLevel)
	logger,err:=cfg.Build()
	if err!=nil {fmt.Fprintln(os.Stderr,err);os.Exit(1)}
	if err:=RunRebuildBuildWorker(t.Context(),os.Args[len(os.Args)-1],os.Stdin,os.Stdout,logger,link);err!=nil{
		fmt.Fprintln(os.Stderr,err);os.Exit(1)
	}
	os.Exit(0)
}
