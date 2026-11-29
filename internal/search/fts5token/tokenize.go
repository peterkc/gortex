// Package fts5token tokenizes text exactly as SQLite's FTS5 indexes the
// symbol_fts tokens column, without SQLite.
package fts5token

import "context"

// maxTokenBytes is FTS5_MAX_TOKEN_SIZE: FTS5 truncates a longer token to this
// many bytes before it indexes it (fts5StorageInsertCallback).
const maxTokenBytes = 32768

// SymbolFTSTokenize returns the terms SQLite's FTS5 indexes for each text
// of the symbol_fts tokens column, in token order: the exact output of the
// tokenizer symbol_fts uses (FTS5's default, unicode61 with its case folding
// and diacritic removal), including its reading of invalid UTF-8 and its
// token size cap. It is a pure-Go port of SQLite 3.54.1's unicode61 tokenizer
// with its default options (remove_diacritics=1, categories "L* N* Co"); a
// text with no terms gets a nil slice. The parity tests compare it with FTS5
// itself on every code point, the FTS fixtures and a corpus sample.
func SymbolFTSTokenize(ctx context.Context, texts []string) ([][]string, error) {
	if len(texts) == 0 {
		return nil, nil
	}
	if ctx == nil {
		ctx = context.Background()
	}
	out := make([][]string, len(texts))
	for i, text := range texts {
		if err := ctx.Err(); err != nil {
			return nil, err
		}
		out[i] = tokenize(text)
	}
	// A cancellation during the last text is reported too, as the SQLite
	// path did.
	if err := ctx.Err(); err != nil {
		return nil, err
	}
	return out, nil
}

// tokenize is fts5UnicodeTokenize over one text. Each iteration of the outer
// loop skips a run of separators, then reads one token, folding it as it goes.
func tokenize(text string) []string {
	var terms []string
	var buf []byte
	i, n := 0, len(text)
	for {
		buf = buf[:0]
		// Skip separators up to the first token character. A diacritic does
		// not start a token.
		for {
			if i >= n {
				return terms
			}
			b := text[i]
			if b < 0x80 {
				i++
				if asciiTokenChar[b] {
					buf = appendASCII(buf, b)
					break
				}
				continue
			}
			c, next := readUTF8(text, i)
			i = next
			if isTokenChar(c) {
				buf = appendFolded(buf, c)
				break
			}
		}
		// Extend the token through token characters and diacritics.
		for i < n {
			b := text[i]
			if b < 0x80 {
				if !asciiTokenChar[b] {
					break
				}
				buf = appendASCII(buf, b)
				i++
				continue
			}
			c, next := readUTF8(text, i)
			i = next
			if !isTokenChar(c) && !isDiacritic(c) {
				break
			}
			buf = appendFolded(buf, c)
		}
		if len(buf) > maxTokenBytes {
			buf = buf[:maxTokenBytes]
		}
		terms = append(terms, string(buf))
	}
}

func appendASCII(buf []byte, b byte) []byte {
	if b >= 'A' && b <= 'Z' {
		b += 'a' - 'A'
	}
	return append(buf, b)
}

// appendFolded appends c folded; a diacritic folds to 0 and is dropped.
func appendFolded(buf []byte, c uint32) []byte {
	if f := fold(c); f != 0 {
		buf = appendUTF8(buf, f)
	}
	return buf
}

// utf8Trans1 is fts5Utf8Trans1: the payload bits of a lead byte 0xC0-0xFF.
var utf8Trans1 = [64]byte{
	0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07,
	0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f,
	0x10, 0x11, 0x12, 0x13, 0x14, 0x15, 0x16, 0x17,
	0x18, 0x19, 0x1a, 0x1b, 0x1c, 0x1d, 0x1e, 0x1f,
	0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07,
	0x08, 0x09, 0x0a, 0x0b, 0x0c, 0x0d, 0x0e, 0x0f,
	0x00, 0x01, 0x02, 0x03, 0x04, 0x05, 0x06, 0x07,
	0x00, 0x01, 0x02, 0x03, 0x00, 0x01, 0x00, 0x00,
}

// readUTF8 is FTS5_READ_UTF8 for the non-ASCII byte at s[i]; it returns the
// code point and the index after it. Like SQLite, it reads a stray
// continuation byte as its own value, takes every following continuation byte
// after a lead byte (wrapping at 32 bits), and maps an overlong form, a
// surrogate, U+FFFE and U+FFFF to U+FFFD.
func readUTF8(s string, i int) (uint32, int) {
	c := uint32(s[i])
	i++
	if c < 0xC0 {
		return c, i
	}
	c = uint32(utf8Trans1[c-0xC0])
	for i < len(s) && s[i]&0xC0 == 0x80 {
		c = c<<6 + uint32(s[i]&0x3F)
		i++
	}
	if c < 0x80 || c&0xFFFFF800 == 0xD800 || c&0xFFFFFFFE == 0xFFFE {
		c = 0xFFFD
	}
	return c, i
}

// appendUTF8 is FTS5_WRITE_UTF8. A value above U+10FFFF keeps only the bits
// that fit the four-byte form, as SQLite writes it.
func appendUTF8(buf []byte, c uint32) []byte {
	switch {
	case c < 0x80:
		return append(buf, byte(c))
	case c < 0x800:
		return append(buf, 0xC0+byte(c>>6&0x1F), 0x80+byte(c&0x3F))
	case c < 0x10000:
		return append(buf, 0xE0+byte(c>>12&0x0F), 0x80+byte(c>>6&0x3F), 0x80+byte(c&0x3F))
	default:
		return append(buf, 0xF0+byte(c>>18&0x07), 0x80+byte(c>>12&0x3F), 0x80+byte(c>>6&0x3F), 0x80+byte(c&0x3F))
	}
}

// tokenCategory is the tokenizer's aCategory for categories "L* N* Co":
// sqlite3Fts5UnicodeCatParse also marks category 0 (unassigned, and every
// value from 1<<20 up), so those code points are token characters too.
var tokenCategory = [32]bool{
	0: true,
	5: true, 6: true, 7: true, 8: true, 9: true, 30: true, // L*
	13: true, 14: true, 15: true, // N*
	31: true, // Co
}

// asciiTokenChar is the tokenizer's aTokenChar.
var asciiTokenChar = asciiTokenChars()

// asciiTokenChars is sqlite3Fts5UnicodeAscii: NUL is never a token character.
func asciiTokenChars() [128]bool {
	var a [128]bool
	for i, t := 0, 0; i < 128; t++ {
		token := tokenCategory[categoryData[t]&0x1F]
		for n := int(categoryData[t]>>5) + i; i < 128 && i < n; i++ {
			a[i] = token
		}
	}
	a[0] = false
	return a
}

func isTokenChar(c uint32) bool {
	return tokenCategory[category(c)]
}

// category is sqlite3Fts5UnicodeCategory.
func category(c uint32) uint16 {
	if c >= 1<<20 {
		return 0
	}
	lo, hi := int(categoryBlock[c>>16]), int(categoryBlock[c>>16+1])
	key := uint16(c)
	res := -1
	for hi > lo {
		mid := (hi + lo) / 2
		if key >= categoryMap[mid] {
			res = mid
			lo = mid + 1
		} else {
			hi = mid
		}
	}
	if res < 0 || int(key) >= int(categoryMap[res])+int(categoryData[res]>>5) {
		return 0
	}
	ret := categoryData[res] & 0x1F
	if ret != 30 {
		return ret
	}
	if (key-categoryMap[res])&1 != 0 {
		return 5
	}
	return 9
}

// isDiacritic is sqlite3Fts5UnicodeIsdiacritic.
func isDiacritic(c uint32) bool {
	if c < 768 || c > 817 {
		return false
	}
	if c < 768+32 {
		return uint32(0x08029FDF)&(uint32(1)<<(c-768)) != 0
	}
	return uint32(0x000361F8)&(uint32(1)<<(c-768-32)) != 0
}

// fold is sqlite3Fts5UnicodeFold with remove_diacritics=1.
func fold(c uint32) uint32 {
	// SQLite takes the code point as an int: a value read from a long run of
	// continuation bytes can pass 0x7FFFFFFF, is negative there and takes the
	// ASCII branch unchanged.
	if c < 128 || c >= 0x80000000 {
		if c >= 'A' && c <= 'Z' {
			return c + 'a' - 'A'
		}
		return c
	}
	if c >= 65536 {
		if c >= 66560 && c < 66600 {
			return c + 40
		}
		return c
	}
	res := 0
	lo, hi := 0, len(foldEntries)-1
	for hi >= lo {
		mid := (hi + lo) / 2
		if c >= uint32(foldEntries[mid].code) {
			res = mid
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	e := foldEntries[res]
	ret := c
	code := uint32(e.code)
	if c < code+uint32(e.nRange) && 0x01&uint32(e.flags)&(code^c) == 0 {
		ret = (c + uint32(foldOffsets[e.flags>>1])) & 0xFFFF
	}
	return removeDiacritic(ret)
}

// removeDiacritic is fts5_remove_diacritic with bComplex=0 (c < 65536).
func removeDiacritic(c uint32) uint32 {
	key := c<<3 | 0x07
	res := 0
	lo, hi := 0, len(diaKeys)-1
	for hi >= lo {
		mid := (hi + lo) / 2
		if key >= uint32(diaKeys[mid]) {
			res = mid
			lo = mid + 1
		} else {
			hi = mid - 1
		}
	}
	if diaChar[res]&hiBit != 0 || c > uint32(diaKeys[res]>>3)+uint32(diaKeys[res]&0x07) {
		return c
	}
	return uint32(diaChar[res] & 0x7F)
}
