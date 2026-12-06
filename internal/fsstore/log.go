package fsstore

import (
	"errors"
	"fmt"
	"io"
	"os"

	"github.com/SaadoGit/ciproxy/internal/scrub"
)

// ErrLogShort means the log file is shorter than the committed cursor says:
// bytes the hub acknowledged are gone, which no replay can repair.
var ErrLogShort = errors.New("fsstore: log file shorter than its committed length")

func logName(attempt string) (string, error) {
	if err := checkID(attempt); err != nil {
		return "", err
	}
	return attempt + ".log", nil
}

// AppendLog appends already-redacted bytes to the attempt's log, fsyncs, and
// returns the file length: the value for public_log_bytes (§5.5).
func (s *Store) AppendLog(attempt string, redacted []byte) (int64, error) {
	name, err := logName(attempt)
	if err != nil {
		return 0, err
	}
	_, statErr := s.logs.Stat(name)
	created := errors.Is(statErr, os.ErrNotExist)
	f, err := s.logs.OpenFile(name, os.O_WRONLY|os.O_APPEND|os.O_CREATE, 0o600)
	if err != nil {
		return 0, err
	}
	defer f.Close()
	if _, err := f.Write(redacted); err != nil {
		return 0, err
	}
	if err := f.Sync(); err != nil {
		return 0, err
	}
	if created {
		if err := syncDir(s.logs); err != nil {
			return 0, err
		}
	}
	fi, err := f.Stat()
	if err != nil {
		return 0, err
	}
	return fi.Size(), nil
}

// TruncateLog cuts the log back to publicBytes, the committed cursor: the
// restart step of §5.5. A file already that long is left alone; a shorter or
// missing one is ErrLogShort, except that no file is fine for zero.
func (s *Store) TruncateLog(attempt string, publicBytes int64) error {
	name, err := logName(attempt)
	if err != nil {
		return err
	}
	f, err := s.logs.OpenFile(name, os.O_RDWR, 0)
	if errors.Is(err, os.ErrNotExist) {
		if publicBytes == 0 {
			return nil
		}
		return fmt.Errorf("%w: no file, committed %d", ErrLogShort, publicBytes)
	}
	if err != nil {
		return err
	}
	defer f.Close()
	fi, err := f.Stat()
	if err != nil {
		return err
	}
	switch {
	case fi.Size() < publicBytes:
		return fmt.Errorf("%w: %d < %d", ErrLogShort, fi.Size(), publicBytes)
	case fi.Size() == publicBytes:
		return nil
	}
	if err := f.Truncate(publicBytes); err != nil {
		return err
	}
	return f.Sync()
}

// ReadLog returns up to maxLen bytes of the log from offset. A missing log, or an
// offset at or past the end, is empty. The caller bounds offset+maxLen by the
// committed public_log_bytes.
func (s *Store) ReadLog(attempt string, offset, maxLen int64) ([]byte, error) {
	name, err := logName(attempt)
	if err != nil {
		return nil, err
	}
	if offset < 0 || maxLen < 0 {
		return nil, errors.New("fsstore: negative log offset or length")
	}
	f, err := s.logs.Open(name)
	if errors.Is(err, os.ErrNotExist) {
		return nil, nil
	}
	if err != nil {
		return nil, err
	}
	defer f.Close()
	buf := make([]byte, maxLen)
	n, err := f.ReadAt(buf, offset)
	if err != nil && !errors.Is(err, io.EOF) {
		return nil, err
	}
	return buf[:n], nil
}

// LogCursors are an attempt's two committed log cursors (§5.5).
type LogCursors struct {
	RawOffset   int64 // raw_input_offset: worker bytes accepted
	PublicBytes int64 // public_log_bytes: redacted file length committed
}

// ChunkResult is the outcome of ApplyChunk. NewRawOffset and NewPublicBytes
// are the values for store.LogAppend when Accepted; otherwise nothing was
// written and NewRawOffset is the acknowledged offset to answer 409 with.
type ChunkResult struct {
	Accepted       bool
	NewRawOffset   int64
	NewPublicBytes int64
}

// ApplyChunk handles a chunk posted at raw offset `at` (§5.5).
//
// If at is not the committed cursor it writes nothing and returns the cursor
// to acknowledge. Otherwise it heals the file to the committed length, runs
// the chunk through a fresh redactor started at the cursor, appends and
// fsyncs the output, and returns the new cursors. complete flushes the
// redactor tail (the result POST); then NewRawOffset is at+len(chunk).
// Without it, NewRawOffset excludes the bytes held back as a possible secret
// prefix, which the worker re-sends.
//
// The caller commits the result with AcceptLog before answering; if that
// fails, the next call heals the file back to the old cursor. red is only a
// template: it is not modified.
func (s *Store) ApplyChunk(attempt string, cur LogCursors, at int64, chunk []byte, complete bool, red *scrub.Redactor) (ChunkResult, error) {
	if at != cur.RawOffset {
		return ChunkResult{NewRawOffset: cur.RawOffset, NewPublicBytes: cur.PublicBytes}, nil
	}
	if err := s.TruncateLog(attempt, cur.PublicBytes); err != nil {
		return ChunkResult{}, err
	}
	r := red.Fresh()
	out := r.Feed(nil, chunk)
	if complete {
		out = r.Flush(out)
	}
	newLen := cur.PublicBytes
	if len(out) > 0 || complete {
		var err error
		if newLen, err = s.AppendLog(attempt, out); err != nil {
			return ChunkResult{}, err
		}
	}
	return ChunkResult{Accepted: true, NewRawOffset: cur.RawOffset + r.Settled(), NewPublicBytes: newLen}, nil
}
