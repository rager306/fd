package main

import (
	"bufio"
	"bytes"
	"compress/gzip"
	"context"
	"encoding/base64"
	"encoding/json"
	"fmt"
	"io"
	"os"
	"strings"
	"sync"
)

var fakeVectorEmbedding = base64.StdEncoding.EncodeToString(make([]byte, 1024*4))

func formatColabUsage(usage colabUsage) string {
	return fmt.Sprintf("Current balance: %.2f compute units\nUsage rate: 0.00/hr\nActive assignments: %d\n", usage.Balance, usage.ActiveAssignments)
}

type colabSuccessState struct {
	mu           sync.Mutex
	uploads      map[string]string
	usageOutputs []string
	usageIndex   int
}

func newFakeColabSuccessRunner(before, after colabUsage) *fakeColabRunner {
	state := &colabSuccessState{
		uploads:      make(map[string]string),
		usageOutputs: []string{formatColabUsage(before), formatColabUsage(after)},
	}
	runner := &fakeColabRunner{}
	runner.runFn = state.handle
	return runner
}

func (s *colabSuccessState) handle(_ context.Context, args []string) (stdoutText, stderrText string, err error) {
	if len(args) == 0 {
		return "", "", fmt.Errorf("empty colab args")
	}
	switch colabSubcommand(args[0]) {
	case subcommandUsage:
		return s.usage(), "", nil
	case subcommandNew, subcommandStop, subcommandExec:
		return "", "", nil
	case subcommandUpload:
		return s.upload(args)
	case subcommandDownload:
		return s.download(args)
	default:
		return "", "", fmt.Errorf("unexpected colab subcommand %q", args[0])
	}
}

func (s *colabSuccessState) usage() string {
	s.mu.Lock()
	defer s.mu.Unlock()
	idx := s.usageIndex
	s.usageIndex++
	if idx >= len(s.usageOutputs) {
		idx = len(s.usageOutputs) - 1
	}
	return s.usageOutputs[idx]
}

func (s *colabSuccessState) upload(args []string) (stdoutText, stderrText string, err error) {
	if len(args) < 5 {
		return "", "", fmt.Errorf("bad upload args")
	}
	s.mu.Lock()
	s.uploads[args[4]] = args[3]
	s.mu.Unlock()
	return "", "", nil
}

func (s *colabSuccessState) download(args []string) (stdoutText, stderrText string, err error) {
	if len(args) < 5 {
		return "", "", fmt.Errorf("bad download args")
	}
	s.mu.Lock()
	input := s.findUploadLocked(args)
	s.mu.Unlock()
	if input == "" {
		return "", "", fmt.Errorf("unknown remote output %s", args[3])
	}
	pair := colabFilePair{input: input, output: args[4]}
	if err := pair.writeVectors(); err != nil {
		return "", "", err
	}
	return "", "", nil
}

func (s *colabSuccessState) findUploadLocked(args []string) string {
	for remoteInput, localInput := range s.uploads {
		if strings.Replace(remoteInput, "-in.jsonl.gz", "-out.jsonl.gz", 1) == args[3] {
			return localInput
		}
	}
	return ""
}

type colabFilePair struct {
	input  string
	output string
}

func (p colabFilePair) writeVectors() error {
	records, err := p.readMisses()
	if err != nil {
		return err
	}
	return p.writeRecords(records)
}

func (p colabFilePair) readMisses() ([]missRecord, error) {
	in, err := os.Open(p.input) //nolint:gosec // G304: test-owned temp input path
	if err != nil {
		return nil, err
	}
	defer func() { _ = in.Close() }()
	gz, err := gzip.NewReader(in)
	if err != nil {
		return nil, err
	}
	defer func() { _ = gz.Close() }()
	return scanFakeMissRecords(gz)
}

func scanFakeMissRecords(reader io.Reader) ([]missRecord, error) {
	scanner := bufio.NewScanner(reader)
	scanner.Buffer(make([]byte, 0, 64<<10), 4<<20)
	var records []missRecord
	for scanner.Scan() {
		if err := appendFakeMissLine(&records, scanner.Bytes()); err != nil {
			return nil, err
		}
	}
	if err := scanner.Err(); err != nil {
		return nil, err
	}
	return records, nil
}

func appendFakeMissLine(out *[]missRecord, raw []byte) error {
	line := bytes.TrimSpace(raw)
	if len(line) == 0 {
		return nil
	}
	var rec missRecord
	if err := json.Unmarshal(line, &rec); err != nil {
		return err
	}
	*out = append(*out, rec)
	return nil
}

func (p colabFilePair) writeRecords(records []missRecord) error {
	out, err := os.Create(p.output) //nolint:gosec // G304: test-owned temp output path
	if err != nil {
		return err
	}
	gz, err := gzip.NewWriterLevel(out, gzip.BestCompression)
	if err != nil {
		_ = out.Close()
		return err
	}
	for _, rec := range records {
		if err := writeFakeVector(gz, rec); err != nil {
			_ = gz.Close()
			_ = out.Close()
			return err
		}
	}
	if err := gz.Close(); err != nil {
		_ = out.Close()
		return err
	}
	return out.Close()
}

func writeFakeVector(w io.Writer, rec missRecord) error {
	return json.NewEncoder(w).Encode(fakeIngestRecord(rec))
}

func fakeIngestRecord(rec missRecord) ingestRecord {
	recType := rec.Type
	if recType == "" {
		recType = recordMiss
	}
	return ingestRecord{Type: recType, Digest: rec.Digest, Embedding: fakeVectorEmbedding}
}
