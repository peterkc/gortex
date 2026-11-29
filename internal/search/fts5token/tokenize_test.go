package fts5token

import (
	"bufio"
	"context"
	"database/sql"
	"encoding/json"
	"fmt"
	"math/rand/v2"
	"os"
	"slices"
	"strings"
	"testing"
	"unicode/utf8"

	"github.com/stretchr/testify/require"
	_ "modernc.org/sqlite"
)

// sqliteSymbolFTSTokenize is the SQLite-backed tokenizer this package used
// before the pure-Go port, kept as the parity oracle: it runs FTS5 on a
// private in-memory database with symbol_fts's column set and default
// tokenizer, and reads each text's terms back through an fts5vocab instance
// table, in token order.
func sqliteSymbolFTSTokenize(ctx context.Context, texts []string) ([][]string, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	db, err := sql.Open("sqlite", ":memory:")
	if err != nil {
		return nil, err
	}
	defer db.Close()
	db.SetMaxOpenConns(1)
	conn, err := db.Conn(ctx)
	if err != nil {
		return nil, err
	}
	defer conn.Close()
	for _, ddl := range []string{
		`CREATE VIRTUAL TABLE t USING fts5(node_id UNINDEXED, repo_prefix UNINDEXED, tokens)`,
		`CREATE VIRTUAL TABLE v USING fts5vocab(t, instance)`,
	} {
		if _, err := conn.ExecContext(ctx, ddl); err != nil {
			return nil, fmt.Errorf("fts tokenize: %w", err)
		}
	}
	tx, err := conn.BeginTx(ctx, nil)
	if err != nil {
		return nil, err
	}
	for i, text := range texts {
		if _, err := tx.ExecContext(ctx, `INSERT INTO t(rowid, node_id, repo_prefix, tokens) VALUES (?, '', '', ?)`, i+1, text); err != nil {
			_ = tx.Rollback()
			return nil, err
		}
	}
	if err := tx.Commit(); err != nil {
		return nil, err
	}
	out := make([][]string, len(texts))
	rows, err := conn.QueryContext(ctx, `SELECT doc, term FROM v ORDER BY doc, offset`)
	if err != nil {
		return nil, err
	}
	defer rows.Close()
	for rows.Next() {
		var doc int64
		var term string
		if err := rows.Scan(&doc, &term); err != nil {
			return nil, err
		}
		if doc >= 1 && doc <= int64(len(texts)) {
			out[doc-1] = append(out[doc-1], term)
		}
	}
	return out, rows.Err()
}

// requireFTS5Parity requires SymbolFTSTokenize to return exactly the oracle's
// terms for every text, byte for byte, including nil for a text with none.
func requireFTS5Parity(t *testing.T, texts []string) {
	t.Helper()
	ctx := context.Background()
	want, err := sqliteSymbolFTSTokenize(ctx, texts)
	require.NoError(t, err)
	got, err := SymbolFTSTokenize(ctx, texts)
	require.NoError(t, err)
	require.Len(t, got, len(want))
	for i := range texts {
		if !slices.Equal(got[i], want[i]) || (got[i] == nil) != (want[i] == nil) {
			t.Fatalf("text %d %q:\n got  %q\n fts5 %q", i, texts[i][:min(len(texts[i]), 200)], got[i], want[i])
		}
	}
}

// appendRawUTF8 encodes a code point up to U+10FFFF without the tokenizer's
// own encoder: the standard encoder for a valid rune, and the three-byte
// form for a surrogate, which the standard encoder refuses.
func appendRawUTF8(b []byte, c uint32) []byte {
	if utf8.ValidRune(rune(c)) {
		return utf8.AppendRune(b, rune(c))
	}
	return append(b, 0xED, 0x80|byte(c>>6&0x3F), 0x80|byte(c&0x3F))
}

// Every code point from U+0000 to U+10FFFF, as raw UTF-8 bytes (surrogates,
// U+FFFE and U+FFFF included), at the start of a token and inside one: this
// checks the category, diacritic and folding tables entry by entry.
func TestTokenizeMatchesFTS5EveryCodePoint(t *testing.T) {
	const perText = 256
	var texts []string
	for lo := uint32(0); lo <= 0x10FFFF; lo += perText {
		var start, middle []byte
		for c := lo; c < lo+perText && c <= 0x10FFFF; c++ {
			start = append(appendRawUTF8(start, c), 'x', ' ')
			middle = append(appendRawUTF8(append(middle, 'x'), c), 'x', ' ')
		}
		texts = append(texts, string(start), string(middle))
	}
	requireFTS5Parity(t, texts)
}

// fixtureTexts are the texts of the FTS tests that compare a tokenizer or a
// ranking with FTS5 (store_sqlite's tokenizer test and benchmark, search's
// non-ASCII and shared-ASCII ranking tests), plus byte sequences where
// FTS5's own UTF-8 reader and token cap decide the terms.
func fixtureTexts() []string {
	texts := []string{
		"Überprüfung café NAÏVE", "日本語 — “quoted”", "plain ascii",
		"Überprüfung1 café naïve résumé — “quoted” config loader handler route1",
		"Überprüfung ueberpruefung check config", "café latte route handler",
		"naïve résumé flip coordinator", "日本語 テスト config loader",
		"straße strasse load config", "— “quoted” checkout route",
		"Ωmega omega dirty sampler", "ÉCOLE école sampler refresh",
		"Grüße grusse matches rule", "año nino niño config",
		"checkout route checkout coordinator", "CHECKOUT.Route Checkout::Coordinator123",
		"check\x00checkout_123\tRoute\r\nroute",
		"ROUTE" + strings.Repeat(" :/_-.\t", 64) + "Checkout", "!!!",
		"", " ", "\x00", "a\x00b", "ǅungla ǈ ǋ ΣΑΣ ς İstanbul ı ﬁ Ⅻ ⓐⒶ Ａｂｃ",
		"e\u0301 \u0301e a\u0300\u0301\u0302b \u0308", "𐐀𐐨 𝔄𝔅 😀x x😀",
		"\x80abc \xbf \xc3 \xc3\xa9\xa9 \xe2\x80 \xed\xa0\x80 \xef\xbf\xbe \xef\xbf\xbf",
		"\xc0\x80 \xc1\xbf \xe0\x80\x80 \xf0\x80\x80\x80 \xf4\x90\x80\x80 \xf7\xbf\xbf\xbf",
		"\xf8\x88\x80\x80\x80 \xfc\x84\x80\x80\x80\x80 \xfe\xff a\xfeb",
		"\xf7" + strings.Repeat("\xbf", 12) + "z \xc0" + strings.Repeat("\x80", 9) + "q",
		strings.Repeat("A", maxTokenBytes-1) + "日" + " tail",
		strings.Repeat("a", maxTokenBytes+5) + " " + strings.Repeat("日", 11000),
	}
	for i := 0; i < 20; i++ {
		texts = append(texts, fmt.Sprintf("Überprüfung%d café naïve résumé — “quoted” config loader handler route%d", i, i))
	}
	return texts
}

func TestTokenizeMatchesFTS5OnFixtures(t *testing.T) {
	requireFTS5Parity(t, fixtureTexts())
}

// Seeded random texts over the bytes and code points where tokenizers
// disagree: separators, case, diacritics, invalid and over-long UTF-8.
func TestTokenizeMatchesFTS5OnRandomTexts(t *testing.T) {
	r := rand.New(rand.NewPCG(2026, 1129))
	tricky := []byte{'A', 'z', '0', '_', ' ', '.', 0x00, 0x7f, 0x80, 0xbf, 0xc0, 0xc3, 0xcc, 0x81, 0xe0, 0xed, 0xef, 0xf0, 0xf4, 0xf8, 0xff}
	texts := make([]string, 20000)
	for i := range texts {
		var b []byte
		n := r.IntN(40)
		switch i % 3 {
		case 0:
			for range n {
				b = append(b, byte(r.IntN(256)))
			}
		case 1:
			for range n {
				b = append(b, tricky[r.IntN(len(tricky))])
			}
		default:
			for range n {
				b = appendRawUTF8(b, []uint32{uint32(r.IntN(0x80)), 0x80 + uint32(r.IntN(0x780)), 0x300 + uint32(r.IntN(0x70)), 0x800 + uint32(r.IntN(0x10FFFF-0x800))}[r.IntN(4)])
			}
		}
		texts[i] = string(b)
	}
	requireFTS5Parity(t, texts)
}

// readCorpus reads a JSON-lines file of symbol_fts tokens texts, one JSON
// string per line.
func readCorpus(t *testing.T, path string) []string {
	t.Helper()
	f, err := os.Open(path)
	require.NoError(t, err)
	defer f.Close()
	var texts []string
	sc := bufio.NewScanner(f)
	sc.Buffer(make([]byte, 0, 1<<20), 64<<20)
	for sc.Scan() {
		var text string
		require.NoError(t, json.Unmarshal(sc.Bytes(), &text), "line %d", len(texts)+1)
		texts = append(texts, text)
	}
	require.NoError(t, sc.Err())
	return texts
}

// testdata/symbol_fts_sample.jsonl holds symbol_fts tokens texts of the D26
// corpus (Gortex at bac1db5d with its own .gortex.yaml, indexed by the native
// SQLite build): every text with a non-ASCII byte (11) and a seeded sample of
// the ASCII ones, 4,490 texts in all.
func TestTokenizeMatchesFTS5OnCorpusSample(t *testing.T) {
	texts := readCorpus(t, "testdata/symbol_fts_sample.jsonl")
	require.Len(t, texts, 4490)
	requireFTS5Parity(t, texts)
}

// GORTEX_FTS5_CORPUS names a full corpus file in the sample's format; the
// test skips without it.
func TestTokenizeMatchesFTS5OnFullCorpus(t *testing.T) {
	path := os.Getenv("GORTEX_FTS5_CORPUS")
	if path == "" {
		t.Skip("GORTEX_FTS5_CORPUS is not set")
	}
	requireFTS5Parity(t, readCorpus(t, path))
}

// Literal terms, for a reader: case folding, diacritic removal, CJK runs kept
// whole, punctuation and "_" as separators.
func TestSymbolFTSTokenizeTerms(t *testing.T) {
	got, err := SymbolFTSTokenize(context.Background(), []string{"Überprüfung café NAÏVE", "日本語 — “quoted”", "foo_bar.Baz9", "!!!"})
	require.NoError(t, err)
	require.Equal(t, [][]string{{"uberprufung", "cafe", "naive"}, {"日本語", "quoted"}, {"foo", "bar", "baz9"}, nil}, got)
}

func TestSymbolFTSTokenizeEmptyAndCancelled(t *testing.T) {
	got, err := SymbolFTSTokenize(context.Background(), nil)
	require.NoError(t, err)
	require.Nil(t, got)

	ctx, cancel := context.WithCancel(context.Background())
	cancel()
	got, err = SymbolFTSTokenize(ctx, []string{"plain ascii"})
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, got)

	// Cancelled while the last text is tokenized: the first Err call, before
	// the text, sees no cancellation; the result must still be the error.
	got, err = SymbolFTSTokenize(&cancelAfter{Context: context.Background(), calls: 1}, []string{"plain ascii"})
	require.ErrorIs(t, err, context.Canceled)
	require.Nil(t, got)
}

// cancelAfter is a context whose Err reports cancellation after calls calls.
type cancelAfter struct {
	context.Context
	calls int
}

func (c *cancelAfter) Err() error {
	if c.calls > 0 {
		c.calls--
		return nil
	}
	return context.Canceled
}
