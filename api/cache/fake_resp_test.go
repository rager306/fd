package cache

import (
	"bufio"
	"bytes"
	"errors"
	"fmt"
	"io"
	"net"
	"strconv"
	"strings"
	"sync"
	"testing"
	"time"
)

const (
	respCmdPing   = "PING"
	respCmdGet    = "GET"
	respCmdMGet   = "MGET"
	respCmdSet    = "SET"
	respCmdDel    = "DEL"
	respCmdUnlink = "UNLINK"
	respCmdScan   = "SCAN"
)

// fakeRESPServer is a minimal stdlib TCP RESP2 server for wire-level unit tests
// of ValkeyCache and TieredCache (MGET chunking, fail-fast partial hits,
// pipelined SetMany, dual-dim Delete, and transport-error cooldown).
type fakeRESPServer struct {
	ln net.Listener

	mu                sync.Mutex
	store             map[string][]byte
	commands          [][]string
	skipRecord        bool
	handler           func(cmd []string) ([]byte, bool)
	pipelineSetExpect int
	conns             map[net.Conn]struct{}
	closed            bool

	wg sync.WaitGroup
}

func newFakeRESPServer(t testing.TB) *fakeRESPServer {
	t.Helper()
	ln, err := net.Listen("tcp", "127.0.0.1:0")
	if err != nil {
		t.Fatalf("listen fake RESP server: %v", err)
	}
	s := &fakeRESPServer{
		ln:    ln,
		store: make(map[string][]byte),
		conns: make(map[net.Conn]struct{}),
	}
	s.wg.Add(1)
	go s.acceptLoop()
	t.Cleanup(s.Close)
	return s
}

func (s *fakeRESPServer) Addr() string {
	return s.ln.Addr().String()
}

func (s *fakeRESPServer) Close() {
	s.mu.Lock()
	if s.closed {
		s.mu.Unlock()
		return
	}
	s.closed = true
	conns := make([]net.Conn, 0, len(s.conns))
	for c := range s.conns {
		conns = append(conns, c)
	}
	s.mu.Unlock()

	_ = s.ln.Close()
	for _, c := range conns {
		_ = c.Close()
	}
	s.wg.Wait()
}

func (s *fakeRESPServer) SetRaw(key string, val []byte) {
	s.mu.Lock()
	cp := make([]byte, len(val))
	copy(cp, val)
	s.store[key] = cp
	s.mu.Unlock()
}

func (s *fakeRESPServer) GetRaw(key string) ([]byte, bool) {
	s.mu.Lock()
	v, ok := s.store[key]
	s.mu.Unlock()
	if !ok {
		return nil, false
	}
	cp := make([]byte, len(v))
	copy(cp, v)
	return cp, true
}

func (s *fakeRESPServer) Commands() [][]string {
	s.mu.Lock()
	defer s.mu.Unlock()
	out := make([][]string, len(s.commands))
	for i, cmd := range s.commands {
		cp := make([]string, len(cmd))
		copy(cp, cmd)
		out[i] = cp
	}
	return out
}

func (s *fakeRESPServer) ResetCommands() {
	s.mu.Lock()
	s.commands = nil
	s.mu.Unlock()
}

func (s *fakeRESPServer) SetHandler(fn func(cmd []string) ([]byte, bool)) {
	s.mu.Lock()
	s.handler = fn
	s.mu.Unlock()
}

// RequirePipelinedSets configures the server to buffer n consecutive SET
// commands on a connection before writing any reply. A non-pipelined sequential
// client deadlocks until the read timeout, proving that the caller pipelined.
func (s *fakeRESPServer) RequirePipelinedSets(n int) {
	s.mu.Lock()
	s.pipelineSetExpect = n
	s.mu.Unlock()
}

func (s *fakeRESPServer) acceptLoop() {
	defer s.wg.Done()
	for {
		conn, err := s.ln.Accept()
		if err != nil {
			return
		}
		s.mu.Lock()
		if s.closed {
			s.mu.Unlock()
			_ = conn.Close()
			return
		}
		s.conns[conn] = struct{}{}
		s.wg.Add(1)
		s.mu.Unlock()
		go s.handleConn(conn)
	}
}

func (s *fakeRESPServer) handleConn(conn net.Conn) {
	defer s.wg.Done()
	defer func() {
		s.mu.Lock()
		delete(s.conns, conn)
		s.mu.Unlock()
		_ = conn.Close()
	}()

	br := bufio.NewReaderSize(conn, 256*1024)
	bw := bufio.NewWriter(conn)
	var pendingSets [][]string

	for {
		if len(pendingSets) > 0 {
			_ = conn.SetReadDeadline(time.Now().Add(time.Second))
		} else {
			_ = conn.SetReadDeadline(time.Time{})
		}
		cmd, err := readRESPCommand(br)
		if err != nil {
			return
		}
		if s.bufferPipelinedSet(&pendingSets, cmd) {
			continue
		}
		if err := s.flushReplies(bw, pendingSets, cmd); err != nil {
			return
		}
		pendingSets = pendingSets[:0]
		if br.Buffered() == 0 {
			if err := bw.Flush(); err != nil {
				return
			}
		}
	}
}

func (s *fakeRESPServer) bufferPipelinedSet(pending *[][]string, cmd []string) bool {
	if len(cmd) == 0 || !strings.EqualFold(cmd[0], respCmdSet) {
		return false
	}
	s.mu.Lock()
	want := s.pipelineSetExpect
	s.mu.Unlock()
	if want <= 1 {
		return false
	}
	*pending = append(*pending, cmd)
	return len(*pending) < want
}

func (s *fakeRESPServer) flushReplies(bw *bufio.Writer, pendingSets [][]string, current []string) error {
	if len(pendingSets) > 0 && len(current) > 0 && strings.EqualFold(current[0], respCmdSet) {
		// current was already appended to pendingSets when the threshold was met.
		for _, cmd := range pendingSets {
			if _, err := bw.Write(s.dispatchCommand(cmd)); err != nil {
				return err
			}
		}
		return bw.Flush()
	}
	for _, cmd := range pendingSets {
		if _, err := bw.Write(s.dispatchCommand(cmd)); err != nil {
			return err
		}
	}
	_, err := bw.Write(s.dispatchCommand(current))
	return err
}

func readRESPCommand(r *bufio.Reader) ([]string, error) {
	line, err := r.ReadString('\n')
	if err != nil {
		return nil, err
	}
	line = strings.TrimSuffix(strings.TrimSuffix(line, "\n"), "\r")
	if line == "" {
		return nil, errors.New("empty RESP line")
	}
	if line[0] != '*' {
		return strings.Fields(line), nil
	}
	n, err := strconv.Atoi(line[1:])
	if err != nil || n < 0 {
		return nil, fmt.Errorf("invalid RESP array header %q", line)
	}
	args := make([]string, n)
	for i := 0; i < n; i++ {
		arg, err := readRESPBulkString(r)
		if err != nil {
			return nil, err
		}
		args[i] = arg
	}
	return args, nil
}

func readRESPBulkString(r *bufio.Reader) (string, error) {
	hdr, err := r.ReadString('\n')
	if err != nil {
		return "", err
	}
	hdr = strings.TrimSuffix(strings.TrimSuffix(hdr, "\n"), "\r")
	if len(hdr) < 2 || hdr[0] != '$' {
		return "", fmt.Errorf("invalid RESP bulk header %q", hdr)
	}
	n, err := strconv.Atoi(hdr[1:])
	if err != nil || n < 0 {
		return "", fmt.Errorf("invalid RESP bulk length %q", hdr)
	}
	buf := make([]byte, n+2)
	if _, err := io.ReadFull(r, buf); err != nil {
		return "", err
	}
	return string(buf[:n]), nil
}

func (s *fakeRESPServer) dispatchCommand(cmd []string) []byte {
	if len(cmd) == 0 {
		return []byte("-ERR empty command\r\n")
	}
	name := strings.ToUpper(cmd[0])
	switch name {
	case "HELLO":
		return []byte("-ERR unknown command 'HELLO'\r\n")
	case "CLIENT":
		return []byte("+OK\r\n")
	}

	s.mu.Lock()
	recorded := cmd
	if !s.skipRecord {
		recorded = make([]string, len(cmd))
		copy(recorded, cmd)
		recorded[0] = name
		s.commands = append(s.commands, recorded)
	}
	handler := s.handler
	s.mu.Unlock()

	if handler != nil {
		if reply, handled := handler(recorded); handled {
			return reply
		}
	}

	switch name {
	case respCmdPing:
		return []byte("+PONG\r\n")
	case respCmdGet:
		return s.handleGet(recorded[1:])
	case respCmdMGet:
		return s.handleMGet(recorded[1:])
	case respCmdSet:
		return s.handleSet(recorded[1:])
	case respCmdDel, respCmdUnlink:
		return s.handleDel(recorded[1:])
	case respCmdScan:
		return s.handleScan(recorded[1:])
	default:
		return []byte(fmt.Sprintf("-ERR unsupported command '%s'\r\n", name))
	}
}

func (s *fakeRESPServer) handleGet(args []string) []byte {
	if len(args) < 1 {
		return []byte("-ERR wrong number of arguments for 'GET'\r\n")
	}
	s.mu.Lock()
	val, ok := s.store[args[0]]
	s.mu.Unlock()
	if !ok {
		return []byte("$-1\r\n")
	}
	return encodeBulkBytes(val)
}

func (s *fakeRESPServer) handleMGet(args []string) []byte {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "*%d\r\n", len(args))
	s.mu.Lock()
	for _, key := range args {
		if val, ok := s.store[key]; ok {
			buf.Write(encodeBulkBytes(val))
		} else {
			buf.WriteString("$-1\r\n")
		}
	}
	s.mu.Unlock()
	return buf.Bytes()
}

func (s *fakeRESPServer) handleSet(args []string) []byte {
	if len(args) < 2 {
		return []byte("-ERR wrong number of arguments for 'SET'\r\n")
	}
	val := []byte(args[1])
	s.mu.Lock()
	s.store[args[0]] = val
	s.mu.Unlock()
	return []byte("+OK\r\n")
}

func (s *fakeRESPServer) handleDel(args []string) []byte {
	var deleted int
	s.mu.Lock()
	for _, key := range args {
		if _, ok := s.store[key]; ok {
			delete(s.store, key)
			deleted++
		}
	}
	s.mu.Unlock()
	return []byte(fmt.Sprintf(":%d\r\n", deleted))
}

func (s *fakeRESPServer) handleScan(args []string) []byte {
	var matchPrefix string
	for i := 1; i+1 < len(args); i++ {
		if strings.EqualFold(args[i], "MATCH") {
			matchPrefix = strings.TrimSuffix(args[i+1], "*")
		}
	}
	s.mu.Lock()
	keys := make([]string, 0, len(s.store))
	for k := range s.store {
		if matchPrefix == "" || strings.HasPrefix(k, matchPrefix) {
			keys = append(keys, k)
		}
	}
	s.mu.Unlock()

	var buf bytes.Buffer
	buf.WriteString("*2\r\n$1\r\n0\r\n")
	fmt.Fprintf(&buf, "*%d\r\n", len(keys))
	for _, k := range keys {
		buf.Write(encodeBulkBytes([]byte(k)))
	}
	return buf.Bytes()
}

func encodeBulkBytes(b []byte) []byte {
	var buf bytes.Buffer
	fmt.Fprintf(&buf, "$%d\r\n", len(b))
	buf.Write(b)
	buf.WriteString("\r\n")
	return buf.Bytes()
}
