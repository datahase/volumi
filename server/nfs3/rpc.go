package nfs3

import (
	"bufio"
	"context"
	"crypto/sha256"
	"crypto/subtle"
	"encoding/binary"
	"errors"
	"io"
	"net"
	"os"
	"sync"
	"sync/atomic"
	"time"
	"unicode"
	"unicode/utf8"
)

type DispatchTiming struct{ Locks, WaitNS, MaxWaitNS, HeldNS uint64 }

func (s *RPC) DispatchTiming() DispatchTiming {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.timing
}

// Includes authenticated replay lookup and batch probes, not socket reads.
func (s *RPC) enter() func() {
	start := time.Now()
	s.mu.Lock()
	locked := time.Now()
	waited := uint64(locked.Sub(start))
	s.timing.Locks++
	s.timing.WaitNS += waited
	s.timing.MaxWaitNS = max(s.timing.MaxWaitNS, waited)
	return func() { s.timing.HeldNS += uint64(time.Since(locked)); s.mu.Unlock() }
}

// RPC serves one disposable client/export across its TCP connections.
// AUTH_SYS asserts identity without proving it. The dispatcher must check
// every opaque file handle independently. Do not expose this to a network.
type RPC struct {
	timing                     DispatchTiming
	darwinSetup                bool
	creates                    *DriveBackend
	createGroups, createCalls  uint64
	batchWrites                bool
	contiguous                 *DriveBackend
	small                      *smallDispatch
	batchCount, batchedRecords uint64
	// The export path becomes public in the local mount table. Never issue a
	// second root capability, including after an unauthenticated UMNT.
	grant    *mountGrant
	export   string
	uid      uint32
	root     []byte
	call     func(context.Context, uint32, []byte) []byte
	mu       sync.Mutex
	mounted  bool
	seen     map[uint32]rpcRecord
	retained int
	order    []uint32 // recent calls in seen, oldest first
	segments []replySegment
	spill    *os.File
	spilled  int64
	oldest   int64     // where the oldest reply in memory lies in the log
	log      *ReplyLog // local-first with a supervisor only
	// Local-first only. Replies to changes wait for one shared local sync.
	set *WorksetBackend

	lanes     *DriveBackend
	open      atomic.Bool // mounted once, so handles are known
	seenAlive atomic.Bool // a question worked after the last goodbye
	laneMu    sync.Mutex
	laneStats LaneTiming
}

const (
	rpcMount        = 100005
	rpcNFS          = 100003
	rpcLimit        = (1 << 20) + 4096 // allow a 1 MiB payload plus headers
	rpcMaxFragments = 64
	rpcMaxCalls     = 65536 // Replies in memory. Reached only while none can move to disk.
	rpcBudget       = 16 << 20
)

const deferredCalls = 128 // replies waiting for a sync, per connection

// EnableDeferredSync lets changes from one connection share local syncs. Call
// it before Serve. A reply still leaves only after its change is durable.
func (s *RPC) EnableDeferredSync(b *WorksetBackend) {
	b.deferred = true
	s.set = b
}

// SaveIdle keeps written bytes from waiting on this Mac for a COMMIT that may
// never come. It ends with ctx.
func (s *RPC) SaveIdle(ctx context.Context) {
	for tick := time.NewTicker(time.Second); ; {
		select {
		case <-ctx.Done():
			tick.Stop()
			return
		case <-tick.C:
			leave := s.enter() // the reply log serves one caller at a time
			s.set.saveIdle()
			leave()
		}
	}
}

// changes reports whether the reply to this NFS call promises durability.
func changes(record []byte) bool {
	if len(record) < 24 || binary.BigEndian.Uint32(record[12:]) != rpcNFS {
		return false
	}
	proc := binary.BigEndian.Uint32(record[20:])
	return proc == 2 || proc >= 7 && proc <= 15 || proc == 21
}

// settle holds a finished reply until everything accepted before it is
// recoverable on this Mac. A failed sync must never look like success.
func (s *RPC) settle(record, reply []byte) []byte {
	if s.set.settle() != nil {
		return rpcWords(binary.BigEndian.Uint32(record), 1, 0, 0, 0, 5)
	}
	return reply
}

// Resume continues an attached mount after its helper died. The kernel keeps
// its handles and never mounts again, so no new mount is granted here.
func (s *RPC) Resume() {
	s.mounted, s.grant = true, &mountGrant{session: new(rpcSession)}
}

// Unmounted reports that the client said goodbye after a mount. It does so
// only when its last write is out.
func (s *RPC) Unmounted() bool {
	s.mu.Lock()
	defer s.mu.Unlock()
	return s.grant != nil && !s.mounted && !s.seenAlive.Load()
}

type rpcSession struct{ marker byte } // non-zero size keeps live pointers distinct
type mountGrant struct {
	session *rpcSession
	digest  [32]byte
}

type rpcRecord struct {
	digest [32]byte
	reply  []byte
}

// ValidVolumeName confines the Finder label to one component. Never clean,
// unescape or normalize the wire path. Both MNT and UMNT match every byte.
func ValidVolumeName(name string) bool {
	if len(name) == 0 || len(name) > 240 || !utf8.ValidString(name) || utf8.RuneCountInString(name) > 60 ||
		name[0] == '.' || name[0] == ' ' || name[len(name)-1] == ' ' {
		return false
	}
	for _, r := range name {
		if !unicode.IsLetter(r) && !unicode.IsNumber(r) && !unicode.IsMark(r) && r != ' ' && r != '.' && r != '_' && r != '-' {
			return false
		}
	}
	return true
}

func NewRPC(export string, uid uint32, root []byte, call func(context.Context, uint32, []byte) []byte) (*RPC, error) {
	// At most 306 bytes out of the 1024-byte MOUNT path field.
	if len(export) < 65 || export[0] != '/' || len(root) < 1 || len(root) > 64 || call == nil ||
		(len(export) > 65 && (export[65] != '/' || !ValidVolumeName(export[66:]))) {
		return nil, errors.New("invalid synthetic NFS export")
	}
	for _, b := range export[1:65] {
		if !(b >= 'a' && b <= 'f' || b >= '0' && b <= '9') {
			return nil, errors.New("invalid export capability")
		}
	}
	return &RPC{export: export, uid: uid, root: append([]byte(nil), root...), call: call, seen: make(map[uint32]rpcRecord)}, nil
}

func rpcWords(values ...uint32) []byte {
	b := make([]byte, 0, len(values)*4)
	for _, v := range values {
		b = binary.BigEndian.AppendUint32(b, v)
	}
	return b
}

type rpcCursor []byte

func (d *rpcCursor) word() (uint32, bool) {
	if len(*d) < 4 {
		return 0, false
	}
	n := binary.BigEndian.Uint32(*d)
	*d = (*d)[4:]
	return n, true
}
func (d *rpcCursor) opaque(max uint32) ([]byte, bool) {
	n, ok := d.word()
	if !ok || n > max {
		return nil, false
	}
	padded := (n + 3) &^ 3
	if int(padded) > len(*d) {
		return nil, false
	}
	for _, v := range (*d)[n:padded] {
		if v != 0 {
			return nil, false
		}
	}
	v := (*d)[:n:n]
	*d = (*d)[padded:]
	return v, true
}

// EnableDarwinSetup must be called before Serve. Darwin uses uid 0 for
// mount negotiation even for user mounts. Root may also read, because macOS
// checks the signature of a program as root before it runs, and kills it when
// that fails. AUTH_SYS proves nothing either way: any local process can claim
// the owner's uid as well. The export and the opaque handles are the secret.
func (s *RPC) EnableDarwinSetup() { s.darwinSetup = true }
func rootMay(proc uint32) bool    { return proc <= 6 && proc != 2 || proc >= 16 && proc <= 20 }
func (s *RPC) sys(raw rpcCursor, setup bool) bool {
	if _, ok := raw.word(); !ok {
		return false
	} // stamp
	if _, ok := raw.opaque(255); !ok {
		return false
	}
	uid, ok := raw.word()
	if !ok || (uid != s.uid && !(s.darwinSetup && setup && uid == 0)) {
		return false
	}
	if _, ok := raw.word(); !ok {
		return false
	} // gid
	n, ok := raw.word()
	return ok && n <= 16 && len(raw) == int(n)*4
}

// One record deadline covers all fragments, including empty fragments.
func rpcRead(conn io.Reader) ([]byte, error) {
	var record []byte
	for i := 0; i < rpcMaxFragments; i++ {
		var buf [4]byte
		if _, err := io.ReadFull(conn, buf[:]); err != nil {
			if err == io.EOF && i > 0 {
				return nil, io.ErrUnexpectedEOF
			}
			return nil, err
		}
		mark := binary.BigEndian.Uint32(buf[:])
		n := int(mark & 0x7fffffff)
		offset := len(record)
		if n > rpcLimit-offset {
			return nil, errors.New("oversized RPC record")
		}
		record = append(record, make([]byte, n)...)
		if _, err := io.ReadFull(conn, record[offset:]); err != nil {
			if err == io.EOF {
				return nil, io.ErrUnexpectedEOF
			}
			return nil, err
		}
		if mark>>31 == 1 {
			return record, nil
		}
	}
	return nil, errors.New("too many RPC fragments")
}

// Serve owns conn. Cancellation interrupts blocked reads and writes.
// As with all Go context callbacks, call must cooperate with cancellation.
func (s *RPC) Serve(ctx context.Context, conn net.Conn) error {
	if conn == nil {
		return errors.New("nil RPC connection")
	}
	defer conn.Close()
	stop := context.AfterFunc(ctx, func() { _ = conn.Close() })
	defer stop()
	if s.lanes != nil {
		return s.serveLanes(ctx, conn)
	}
	session := new(rpcSession)
	var input io.Reader = conn
	var buffered *bufio.Reader
	if s.batchWrites {
		buffered = bufio.NewReaderSize(conn, 256<<10)
		input = buffered
	}
	var writing sync.Mutex
	var waiting sync.WaitGroup
	defer waiting.Wait()
	reads, cancelReads := context.WithCancel(ctx)
	defer cancelReads()
	slots := make(chan struct{}, deferredCalls)
	for {
		if err := ctx.Err(); err != nil {
			return err
		}
		if err := conn.SetReadDeadline(time.Now().Add(30 * time.Second)); err != nil {
			// A net.Pipe peer may close between the last successful reply
			// and this next frame boundary. Never suppress a partial read.
			if ctx.Err() != nil {
				return ctx.Err()
			}
			if errors.Is(err, io.ErrClosedPipe) {
				return nil
			}
			return err
		}
		record, err := rpcRead(input)
		if ctx.Err() != nil {
			return ctx.Err()
		}
		if err == io.EOF {
			return nil
		}
		if err != nil {
			return err
		}
		if len(record) < 4 {
			return io.ErrUnexpectedEOF
		}
		var replies [][]byte
		if buffered != nil && buffered.Buffered() >= 4 {
			replies = s.tryBatch(ctx, record, buffered)
		}
		if len(replies) == 0 {
			replies = [][]byte{s.answerSession(ctx, record, session)}
		}
		if s.set != nil {
			send := func(reply []byte) error {
				writing.Lock()
				defer writing.Unlock()
				if err := conn.SetWriteDeadline(time.Now().Add(15 * time.Second)); err != nil {
					return err
				}
				_, err := conn.Write(append(rpcWords(uint32(len(reply))|1<<31), reply...))
				return err
			}
			if postponedRead(record, replies[0]) {
				slots <- struct{}{}
				waiting.Add(1)
				go func() {
					defer waiting.Done()
					defer func() { <-slots }()
					if send(s.awaitRead(reads, record, session, replies[0])) != nil {
						conn.Close()
					}
				}()
				continue
			}
			if !changes(record) {
				if err := send(replies[0]); err != nil {
					return err
				}
				continue
			}
			// Calls still execute in arrival order. Only replies overlap.
			slots <- struct{}{}
			waiting.Add(1)
			go func() {
				defer waiting.Done()
				defer func() { <-slots }()
				if send(s.settle(record, replies[0])) != nil {
					conn.Close()
				}
			}()
			continue
		}
		if err := conn.SetWriteDeadline(time.Now().Add(15 * time.Second)); err != nil {
			return err
		}
		out := make(net.Buffers, 0, 2*len(replies))
		for _, reply := range replies {
			out = append(out, rpcWords(uint32(len(reply))|1<<31), reply)
		}
		if _, err := out.WriteTo(conn); err != nil {
			return err
		}
	}
}

// readPatience ends well before macOS repeats a call.
const readPatience = 20 * time.Second

func postponedRead(record, reply []byte) bool {
	return len(record) >= 24 && binary.BigEndian.Uint32(record[12:]) == rpcNFS && binary.BigEndian.Uint32(record[20:]) == 6 &&
		len(reply) >= 28 && binary.BigEndian.Uint32(reply[24:]) == jukebox
}

// awaitRead answers a read once its bytes are here, while other calls go on.
// Told to come back later, macOS would sleep for at least 5 seconds.
func (s *RPC) awaitRead(ctx context.Context, record []byte, session *rpcSession, reply []byte) []byte {
	for end := time.Now().Add(readPatience); time.Now().Before(end); {
		var progress <-chan struct{}
		if set := s.set.Set(); set != nil {
			progress = set.Progress()
		}
		if reply = s.answerSession(ctx, record, session); !postponedRead(record, reply) {
			break
		}
		select {
		case <-progress:
		case <-time.After(time.Second):
		case <-ctx.Done():
			return reply
		}
	}
	return reply
}

func (s *RPC) answer(ctx context.Context, record []byte) []byte {
	return s.answerSession(ctx, record, new(rpcSession))
}

func (s *RPC) answerSession(ctx context.Context, record []byte, session *rpcSession) []byte {
	d := rpcCursor(record)
	xid, _ := d.word()
	// REPLY, MSG_ACCEPTED, AUTH_NONE verifier.
	accepted := func(status uint32) []byte { return rpcWords(xid, 1, 0, 0, 0, status) }
	authErr := func(status uint32) []byte { return rpcWords(xid, 1, 1, 1, status) }
	kind, ok := d.word()
	if !ok || kind != 0 || len(d) < 16 || len(record)%4 != 0 {
		return accepted(4)
	}
	version, _ := d.word()
	if version != 2 {
		return rpcWords(xid, 1, 1, 0, 2, 2)
	}
	program, _ := d.word()
	vers, _ := d.word()
	proc, _ := d.word()
	flavor, ok := d.word()
	cred, valid := d.opaque(400)
	if !ok || !valid {
		return authErr(1)
	}
	if !(proc == 0 && flavor == 0 && len(cred) == 0) && !(flavor == 1 && s.sys(cred, program == rpcMount || rootMay(proc))) {
		return authErr(1)
	}
	vf, ok := d.word()
	verifier, valid := d.opaque(400)
	if !ok || !valid || vf != 0 || len(verifier) != 0 {
		return authErr(3)
	}
	if program != rpcMount && program != rpcNFS {
		return accepted(1)
	}
	// macOS mounts with version 3 and says goodbye with version 1, whose UMNT
	// is the same.
	if vers != 3 && !(vers == 1 && program == rpcMount && proc == 3) {
		return append(accepted(2), rpcWords(3, 3)...)
	}
	if proc == 0 {
		if len(d) != 0 {
			return accepted(4)
		}
		return accepted(0)
	}
	if program == rpcMount {
		if proc != 1 && proc != 3 {
			return accepted(3)
		}
		name, ok := d.opaque(1024)
		if !ok || len(d) != 0 {
			return accepted(4)
		}
		if subtle.ConstantTimeCompare(name, []byte(s.export)) != 1 {
			if proc == 1 {
				return append(accepted(0), rpcWords(13)...)
			}
			return authErr(1)
		}
	} else if proc > 21 {
		return accepted(3)
	}

	if _, ok := ctx.Value(lookKey{}).(*look); ok {
		// Changes nothing, so it needs no place in the reply cache and no lock.
		body := s.call(ctx, proc, d)
		if len(body) < 4 || len(body)%4 != 0 || len(body) > rpcLimit-24 {
			return accepted(5)
		}
		if binary.BigEndian.Uint32(body) == 0 {
			s.seenAlive.Store(true) // see below
		}
		return append(accepted(0), body...)
	}
	// Serialize check, dispatch and reply retention. No reply is ever dropped.
	// Without room, fail new calls closed and keep answering old ones.
	digest := sha256.Sum256(record)
	defer s.enter()()
	defer s.log.release()
	if program == rpcNFS && !s.mounted && s.grant == nil {
		return authErr(1)
	}
	// Check before replay lookup: a byte-identical MNT over a different
	// connection must never recover the cached root handle. TCP reconnects
	// may still use already issued opaque handles. A fresh mount needs a
	// fresh helper. AUTH_SYS cannot prevent a race before the first grant
	// or the use of a stolen handle.
	if program == rpcMount && proc == 1 && s.grant != nil &&
		(!s.mounted || s.grant.session != session || s.grant.digest != digest) {
		return append(accepted(0), rpcWords(13)...)
	}
	prev, ok, err := s.recall(xid)
	if err != nil {
		return accepted(5)
	}
	if ok {
		if prev.digest != digest {
			return accepted(4)
		}
		return prev.reply
	}
	// Only mutating calls need replay storage. Re-evaluate side-effect-free
	// reads and barriers against current state.
	// Repeating MNT or UMNT changes nothing, and a later helper must see them.
	cache := program == rpcMount && s.log == nil || program == rpcNFS && (proc == 2 || proc == 7 || (proc >= 8 && proc <= 15))
	if cache && !s.room() {
		// The call did not run. Still allow the client to detach.
		if program == rpcMount && proc == 3 {
			s.mounted = false
			s.seenAlive.Store(false)
			return accepted(0)
		}
		return accepted(5)
	}
	if ctx.Err() != nil {
		return accepted(5)
	}
	reply := accepted(0)
	if program == rpcMount {
		s.mounted = proc == 1
		s.seenAlive.Store(false)
		if s.mounted {
			s.grant = &mountGrant{session: session, digest: digest}
			s.open.Store(true)
			reply = append(reply, rpcWords(0, uint32(len(s.root)))...)
			reply = append(reply, s.root...)
			for len(reply)%4 != 0 {
				reply = append(reply, 0)
			}
			reply = append(reply, rpcWords(1, 1)...)
		}
	} else {
		body := s.call(ctx, proc, d)
		if len(body) < 4 || len(body)%4 != 0 || len(body) > rpcLimit-len(reply) {
			reply = accepted(5)
		} else {
			reply = append(reply, body...)
			// Every account sees the export path and can forge its UMNT. Only the
			// kernel has a handle, and it uses none after a real one.
			s.mounted = s.mounted || binary.BigEndian.Uint32(body) == 0
		}
	}
	if cache {
		s.keep(xid, rpcRecord{digest, reply})
	}
	return reply
}
