package netdb

import (
	"bufio"
	"bytes"
	"encoding/json"
	"errors"
	"io"
	"os"
	"regexp"
	"strings"
)

// MaxInlineBody is the inline-vs-file cutoff shared by text and binary payloads
// (request bodies, response bodies, and WebSocket frames). Anything larger is
// written atomically under bodiesDir and only its file path is stored in SQLite.
const MaxInlineBody = 64 << 10 // 64KB

const (
	streamSearchChunkBytes = 64 << 10 // 64KB per read when scanning external body files
	streamSearchMaxBytes   = 32 << 20 // cap single-file scan at 32MB to stay responsive
	maxPrettyFormatBytes   = 8 << 20  // cap JSON pretty-indent allocation at 8MB
)

// safeBodyFilename sanitises a request/frame identifier into a flat filename so
// Windows path separators, colons, or traversal segments can never escape bodiesDir.
func safeBodyFilename(id, side string) string {
	var b strings.Builder
	b.Grow(len(id) + len(side) + 1)
	for i := 0; i < len(id); i++ {
		c := id[i]
		if (c >= 'a' && c <= 'z') || (c >= 'A' && c <= 'Z') || (c >= '0' && c <= '9') || c == '.' || c == '_' || c == '-' {
			b.WriteByte(c)
		} else {
			b.WriteByte('_')
		}
	}
	name := b.String()
	if name == "" || name == "." || name == ".." {
		name = "body"
	}
	if len(name) > 120 {
		name = name[:120]
	}
	return name + "." + side
}

// ReadBodyHeadTail reads only the leading `head` bytes and trailing `tail` bytes
// of a payload, avoiding loading multi-megabyte external files into memory.
// When the payload fits within head+tail bytes, full is returned in headBuf and
// tailBuf is nil.
func ReadBodyHeadTail(inline []byte, file string, head, tail int) (headBuf, tailBuf []byte, totalSize int64, fromFile bool, err error) {
	if head < 0 {
		head = 0
	}
	if tail < 0 {
		tail = 0
	}
	if file != "" {
		f, ferr := os.Open(file)
		if ferr == nil {
			defer f.Close()
			info, serr := f.Stat()
			if serr != nil {
				return nil, nil, 0, true, serr
			}
			totalSize = info.Size()
			if totalSize == 0 {
				return nil, nil, 0, true, nil
			}
			if totalSize <= int64(head+tail) {
				buf := make([]byte, totalSize)
				n, rerr := io.ReadFull(f, buf)
				if rerr != nil && !errors.Is(rerr, io.ErrUnexpectedEOF) && !errors.Is(rerr, io.EOF) {
					return nil, nil, totalSize, true, rerr
				}
				return buf[:n], nil, totalSize, true, nil
			}
			if head > 0 {
				headBuf = make([]byte, head)
				n, rerr := f.ReadAt(headBuf, 0)
				if rerr != nil && !errors.Is(rerr, io.EOF) {
					return nil, nil, totalSize, true, rerr
				}
				headBuf = headBuf[:n]
			}
			if tail > 0 {
				tailBuf = make([]byte, tail)
				n, rerr := f.ReadAt(tailBuf, totalSize-int64(tail))
				if rerr != nil && !errors.Is(rerr, io.EOF) {
					return nil, nil, totalSize, true, rerr
				}
				tailBuf = tailBuf[:n]
			}
			return headBuf, tailBuf, totalSize, true, nil
		}
		if len(inline) == 0 {
			return nil, nil, 0, true, ferr
		}
	}
	totalSize = int64(len(inline))
	if totalSize == 0 {
		return nil, nil, 0, false, nil
	}
	if totalSize <= int64(head+tail) {
		return inline, nil, totalSize, false, nil
	}
	return inline[:head], inline[len(inline)-tail:], totalSize, false, nil
}

// ReadBodyRange reads a bounded byte slice from either an external file (via
// ReadAt) or an inline BLOB without reading the whole payload into memory.
func ReadBodyRange(inline []byte, file string, offset, length int64) (chunk []byte, totalSize int64, hasMore bool, err error) {
	if offset < 0 {
		offset = 0
	}
	if length <= 0 {
		length = 4096
	}
	if file != "" {
		f, ferr := os.Open(file)
		if ferr == nil {
			defer f.Close()
			info, serr := f.Stat()
			if serr != nil {
				return nil, 0, false, serr
			}
			totalSize = info.Size()
			if offset >= totalSize {
				return nil, totalSize, false, nil
			}
			rem := totalSize - offset
			want := length
			if want > rem {
				want = rem
			}
			buf := make([]byte, want)
			n, rerr := f.ReadAt(buf, offset)
			if rerr != nil && !errors.Is(rerr, io.EOF) {
				return nil, totalSize, false, rerr
			}
			return buf[:n], totalSize, offset+int64(n) < totalSize, nil
		}
		if len(inline) == 0 {
			return nil, 0, false, ferr
		}
	}
	totalSize = int64(len(inline))
	if offset >= totalSize {
		return nil, totalSize, false, nil
	}
	end := offset + length
	if end > totalSize {
		end = totalSize
	}
	return inline[offset:end], totalSize, end < totalSize, nil
}

// ReadBodyLines returns a 1-based inclusive line range. In non-pretty mode it
// streams line-by-line from external files and stops as soon as `end` is passed.
func ReadBodyLines(inline []byte, file string, start, end int, pretty bool) (string, bool, error) {
	if start < 1 {
		start = 1
	}
	if end < start {
		end = start
	}
	if pretty {
		var data []byte
		if file != "" {
			info, err := os.Stat(file)
			if err != nil {
				if len(inline) == 0 {
					return "", false, err
				}
				data = inline
			} else if info.Size() > maxPrettyFormatBytes {
				return "", false, errors.New("文件过大，无法 pretty 格式化；请改用 offset/length 分段读取或 pretty=false 按行读取")
			} else {
				raw, rerr := os.ReadFile(file)
				if rerr != nil {
					return "", false, rerr
				}
				data = raw
			}
		} else {
			data = inline
		}
		var buf bytes.Buffer
		if err := json.Indent(&buf, data, "", "  "); err == nil {
			data = buf.Bytes()
		}
		return sliceLinesFromBytes(data, start, end), hasMoreLines(data, end), nil
	}

	var reader io.Reader
	if file != "" {
		f, err := os.Open(file)
		if err == nil {
			defer f.Close()
			reader = f
		} else if len(inline) == 0 {
			return "", false, err
		}
	}
	if reader == nil {
		reader = bytes.NewReader(inline)
	}

	br := bufio.NewReaderSize(reader, 64<<10)
	var out []string
	lineNo := 0
	hasMore := false
	for {
		line, err := br.ReadString('\n')
		if len(line) > 0 {
			lineNo++
			trimmed := strings.TrimSuffix(line, "\n")
			if lineNo >= start && lineNo <= end {
				out = append(out, trimmed)
			} else if lineNo > end {
				hasMore = true
				break
			}
		}
		if err != nil {
			if errors.Is(err, io.EOF) {
				break
			}
			return "", false, err
		}
	}
	return strings.Join(out, "\n"), hasMore, nil
}

func sliceLinesFromBytes(data []byte, start, end int) string {
	lines := strings.Split(string(data), "\n")
	if start > len(lines) {
		return ""
	}
	if end > len(lines) {
		end = len(lines)
	}
	return strings.Join(lines[start-1:end], "\n")
}

func hasMoreLines(data []byte, end int) bool {
	return bytes.Count(data, []byte{'\n'})+1 > end
}

// matchTermsInFile streams an external file in 64KB chunks with an overlap window
// and records which term indices appear in the file. Non-regex matching is ASCII
// case-insensitive to match SQLite LIKE semantics.
func matchTermsInFile(path string, terms []Term, compiled []*regexp.Regexp, useRegex bool, hits []bool) {
	if path == "" || allTrue(hits) {
		return
	}
	f, err := os.Open(path)
	if err != nil {
		return
	}
	defer f.Close()

	overlap := 256
	var lowered [][]byte
	if !useRegex {
		lowered = make([][]byte, len(terms))
		for i, t := range terms {
			lowered[i] = bytes.ToLower([]byte(t.Text))
			if len(lowered[i]) > overlap {
				overlap = len(lowered[i])
			}
		}
	}

	buf := make([]byte, streamSearchChunkBytes)
	var carry []byte
	var scanned int64
	for scanned < streamSearchMaxBytes && !allTrue(hits) {
		n, rerr := f.Read(buf)
		if n > 0 {
			scanned += int64(n)
			window := buf[:n]
			if len(carry) > 0 {
				combined := make([]byte, len(carry)+n)
				copy(combined, carry)
				copy(combined[len(carry):], window)
				window = combined
			}
			if useRegex {
				for i, re := range compiled {
					if !hits[i] && re.Match(window) {
						hits[i] = true
					}
				}
			} else {
				low := bytes.ToLower(window)
				for i, needle := range lowered {
					if !hits[i] && bytes.Contains(low, needle) {
						hits[i] = true
					}
				}
			}
			if len(window) >= overlap {
				carry = append(carry[:0], window[len(window)-overlap:]...)
			} else {
				carry = append(carry[:0], window...)
			}
		}
		if rerr != nil {
			break
		}
	}
}

func matchTermsInBytes(data []byte, terms []Term, compiled []*regexp.Regexp, useRegex bool, hits []bool) {
	if len(data) == 0 || allTrue(hits) {
		return
	}
	if useRegex {
		for i, re := range compiled {
			if !hits[i] && re.Match(data) {
				hits[i] = true
			}
		}
		return
	}
	low := bytes.ToLower(data)
	for i, t := range terms {
		if !hits[i] && bytes.Contains(low, bytes.ToLower([]byte(t.Text))) {
			hits[i] = true
		}
	}
}

func allTrue(s []bool) bool {
	for _, v := range s {
		if !v {
			return false
		}
	}
	return true
}

func evalTermHits(terms []Term, hits []bool, op string) bool {
	matched := op != "or"
	for i, t := range terms {
		hit := hits[i]
		if t.Negate {
			hit = !hit
		}
		if op == "or" {
			if hit {
				return true
			}
		} else if !hit {
			return false
		}
	}
	return matched
}

// isSkipSearchMedia returns true for pure binary media MIME types where text
// search across megabytes of compressed pixels/audio is noisy and wasteful.
func isSkipSearchMedia(kind, mime string) bool {
	if kind != "binary" {
		return false
	}
	m := strings.ToLower(mime)
	return strings.HasPrefix(m, "image/") || strings.HasPrefix(m, "video/") ||
		strings.HasPrefix(m, "audio/") || strings.HasPrefix(m, "font/")
}
