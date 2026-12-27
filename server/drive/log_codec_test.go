package drive

import (
	"bytes"
	"encoding/binary"
	"encoding/json"
	"io"
	"reflect"
	"strconv"
	"strings"
	"syscall"
	"testing"
	"testing/iotest"
)

func logFixture() logRecord {
	return logRecord{Revision: 1, Next: 4, Receipt: Receipt{1, digest([]byte("operation")), "request1"}, Parent: digest([]byte("catalog")), Delta: tree{
		Paths: map[string]uint64{"/entry": 3}, Nodes: map[uint64]Entry{
			3: {Inode: 3, Kind: "file", Mode: 0600, Size: 4, Version: 1, Links: 1, Hash: digest([]byte("data")), Xattrs: map[string][]byte{"sample": {0, 1, 255}}},
		},
	}}
}

func TestLogCodecStream(t *testing.T) {
	first := logFixture()
	one, h, err := encodeLogRecord(first)
	if err != nil || h != digest(one) {
		t.Fatal(err, h)
	}
	second := logRecord{Revision: 2, Next: 4, Receipt: Receipt{2, digest([]byte("delete")), "request2"}, Parent: h, Delta: tree{Paths: map[string]uint64{"/entry": 0}, Nodes: map[uint64]Entry{3: {}}}}
	two, h2, err := encodeLogRecord(second)
	if err != nil || h2 != digest(two) {
		t.Fatal(err, h2)
	}
	stream := iotest.OneByteReader(bytes.NewReader(append(one, two...)))
	for i, want := range []logRecord{first, second} {
		got, hash, n, err := readLogRecord(stream)
		if err != nil || !reflect.DeepEqual(got, want) || hash != []string{h, h2}[i] || n != int64([]int{len(one), len(two)}[i]) {
			t.Fatal(i, err, n)
		}
	}
	if _, hash, n, err := readLogRecord(stream); err != io.EOF || n != 0 || hash != "" {
		t.Fatal(err, n)
	}
}

func TestLogCodecEveryCutAndBit(t *testing.T) {
	raw, _, err := encodeLogRecord(logFixture())
	if err != nil {
		t.Fatal(err)
	}
	for cut := 0; cut < len(raw); cut++ {
		want := io.ErrUnexpectedEOF
		if cut == 0 {
			want = io.EOF
		}
		got, h, n, err := readLogRecord(bytes.NewReader(raw[:cut]))
		if err != want || h != "" || !reflect.DeepEqual(got, logRecord{}) || n != int64(cut) {
			t.Fatalf("cut %d: %d %v", cut, n, err)
		}
	}
	for i := range raw {
		for bit := 0; bit < 8; bit++ {
			raw[i] ^= 1 << bit
			got, h, n, err := readLogRecord(bytes.NewReader(raw))
			raw[i] ^= 1 << bit
			if err != corrupt || h != "" || !reflect.DeepEqual(got, logRecord{}) || n > int64(len(raw)) {
				t.Fatalf("byte %d bit %d: %v", i, bit, err)
			}
		}
	}
	t.Logf("checked %d truncations and %d bit flips", len(raw), 8*len(raw))
}

type finalLogError struct{ *bytes.Reader }

func (r finalLogError) Read(p []byte) (int, error) {
	n, err := r.Reader.Read(p)
	if r.Len() == 0 {
		return n, syscall.EIO
	}
	return n, err
}

func TestLogCodecStrict(t *testing.T) {
	r := logFixture()
	raw, _, err := encodeLogRecord(r)
	if err != nil {
		t.Fatal(err)
	}
	if _, h, n, e := readLogRecord(finalLogError{bytes.NewReader(raw)}); e != syscall.EIO || h != "" || n != int64(len(raw)) {
		t.Fatal(n, e)
	}
	for _, length := range []uint32{0, maxCatalog + 1, ^uint32(0)} {
		header := bytes.Clone(raw[:logFrameHeader])
		binary.BigEndian.PutUint32(header[len(logFrameMagic):], length)
		binary.BigEndian.PutUint32(header[len(logFrameMagic)+4:], ^length)
		if _, _, n, err := readLogRecord(bytes.NewReader(header)); n != int64(logFrameHeader) || err != corrupt {
			t.Fatal(length, n, err)
		}
	}
	body, err := json.Marshal(r)
	if err != nil {
		t.Fatal(err)
	}
	for _, prefix := range []string{" ", "\"Revision\":1,", "\"extra\":1,"} {
		altered := append([]byte("{"+prefix), body[1:]...)
		if _, _, _, err := readLogRecord(bytes.NewReader(frameLogBody(altered))); err != corrupt {
			t.Fatal("accepted noncanonical body", prefix)
		}
	}
	for i, breakIt := range []func(*logRecord){
		func(r *logRecord) { r.Parent = "bad" },
		func(r *logRecord) { r.Revision++ },
		func(r *logRecord) { r.Next = 3 },
		func(r *logRecord) { r.Receipt.ID = "../" },
		func(r *logRecord) { r.Delta.Paths = nil },
		func(r *logRecord) { r.Delta.Paths["/../x"] = 3 },
		func(r *logRecord) { r.Delta.Nodes[3] = Entry{Mode: 1} },
		func(r *logRecord) { r.Delta.Blocks = map[uint64][]string{3: {"bad"}} },
	} {
		bad := logFixture()
		breakIt(&bad)
		if _, _, e := encodeLogRecord(bad); e != corrupt {
			t.Fatal(i, e)
		}
		altered, e := json.Marshal(bad)
		if e != nil {
			t.Fatal(e)
		}
		if _, _, _, e := readLogRecord(bytes.NewReader(frameLogBody(altered))); e != corrupt {
			t.Fatal(i, e)
		}
	}
}

func TestLogCodecInline(t *testing.T) {
	one := bytes.Repeat([]byte{1}, 32<<10)
	two := bytes.Repeat([]byte{2}, 32<<10)
	files := func(payloads ...[]byte) logRecord {
		r := logFixture()
		r.Inline = map[string][]byte{}
		for i, b := range payloads {
			id := uint64(i + 3)
			e := r.Delta.Nodes[3]
			e.Inode, e.Size, e.Hash = id, int64(len(b)), digest(b)
			r.Delta.Nodes[id] = e
			if i != 0 {
				r.Delta.Paths["/entry"+strconv.Itoa(i)] = id
			}
			r.Inline[e.Hash] = b
			r.Next = id + 1
		}
		return r
	}
	roundTrip := func(r logRecord) {
		t.Helper()
		raw, h, err := encodeLogRecord(r)
		if err != nil {
			t.Fatal(err)
		}
		got, hash, size, err := readLogRecord(bytes.NewReader(raw))
		if err != nil || hash != h || size != int64(len(raw)) || !reflect.DeepEqual(r, got) {
			t.Fatalf("inline round trip failed, size=%d err=%v", size, err)
		}
	}
	roundTrip(files(one, two, []byte{}))
	many := make([][]byte, 65)
	for i := range many {
		many[i] = []byte{byte(i)}
	}
	roundTrip(files(many[:64]...))

	parts := files(one)
	e := parts.Delta.Nodes[3]
	tail := []byte{9}
	e.Size++
	e.Hash = digest(append(bytes.Clone(one), tail...))
	parts.Delta.Nodes[3] = e
	parts.Delta.Blocks = map[uint64][]string{3: {digest(one), digest(tail)}}
	parts.Inline[digest(tail)] = tail
	roundTrip(parts)
	delete(parts.Inline, digest(one))
	roundTrip(parts)
	e.Size++
	parts.Delta.Nodes[3] = e

	wrongDigest := files(one)
	wrongDigest.Inline[digest(one)] = two
	orphan := files(one)
	orphan.Inline[digest(two)] = two
	duplicate := files(one, one)
	roundTrip(duplicate)
	e = duplicate.Delta.Nodes[4]
	e.Size--
	duplicate.Delta.Nodes[4] = e
	upper := files(one)
	upper.Inline = map[string][]byte{strings.ToUpper(digest(one)): one}
	oversized := files(append(bytes.Clone(one), 1))
	oversized.Delta.Blocks = map[uint64][]string{3: {digest(one), digest([]byte{1})}}
	for name, r := range map[string]logRecord{
		"nil": files(nil), "item count": files(many...), "total": files(one, two, tail),
		"item size": oversized, "tail size": parts, "digest": wrongDigest,
		"orphan": orphan, "conflicting size": duplicate, "uppercase": upper,
	} {
		t.Run(name, func(t *testing.T) {
			if raw, h, err := encodeLogRecord(r); err != corrupt || raw != nil || h != "" {
				t.Fatalf("encode: %v", err)
			}
			body, err := json.Marshal(r)
			if err != nil {
				t.Fatal(err)
			}
			raw := frameLogBody(body)
			got, h, n, err := readLogRecord(bytes.NewReader(raw))
			if err != corrupt || h != "" || !reflect.DeepEqual(got, logRecord{}) || n != int64(len(raw)) {
				t.Fatalf("read: %v %d", err, n)
			}
		})
	}
}
