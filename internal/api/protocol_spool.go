package api

import (
	"context"
	"crypto/aes"
	"crypto/cipher"
	"crypto/rand"
	"encoding/binary"
	"errors"
	"io"
	"os"
	"sync"

	"github.com/GokhanOfficial/telegramdrive/internal/config"
	"golang.org/x/sys/unix"
)

const (
	spoolConcurrency = 2
	spoolFreeReserve = 256 << 20
	spoolBuffer      = 64 << 10
)

var (
	errSpoolDisabled = errors.New("unknown-length uploads require the upload spool")
	errSpoolFull     = errors.New("upload spool capacity exhausted")
	errSpoolBusy     = errors.New("upload spool concurrency limit reached")
	errSpoolIO       = errors.New("upload spool is unavailable")
)

type uploadSpool struct {
	config config.SpoolConfig
	mu     sync.Mutex
	active int
	bytes  int64
}

// stagedUpload owns an unlinked file and its reservation until release.
// Files can be reread from offset zero without a second staging copy.
type stagedUpload struct {
	spool    *uploadSpool
	file     *os.File
	block    cipher.Block
	size     int64
	heldSlot bool
}

func (f *stagedUpload) reader() io.Reader { return f.section(0, f.size) }

// section reads n bytes from off. Sections can be read concurrently.
func (f *stagedUpload) section(off, n int64) io.Reader {
	var counter, skipped [aes.BlockSize]byte
	binary.BigEndian.PutUint64(counter[aes.BlockSize-8:], uint64(off/aes.BlockSize))
	stream := cipher.NewCTR(f.block, counter[:])
	stream.XORKeyStream(skipped[:off%aes.BlockSize], skipped[:off%aes.BlockSize])
	return &cipher.StreamReader{S: stream, R: io.NewSectionReader(f.file, off, n)}
}

func (f *stagedUpload) release() {
	if f.file != nil {
		_ = f.file.Close()
	}
	f.spool.mu.Lock()
	f.spool.bytes -= f.size
	if f.heldSlot {
		f.spool.active--
	}
	f.spool.mu.Unlock()
}

func (s *uploadSpool) open(ctx context.Context, body io.Reader, readDeadline func()) (*stagedUpload, error) {
	f, err := s.stage(ctx, body, maxUploadSize, true, readDeadline)
	if err != nil {
		if errors.Is(err, errStageSize) {
			return nil, errSpoolFull
		}
		if errors.Is(err, errSpoolFull) || errors.Is(err, errSpoolBusy) ||
			errors.Is(err, errSpoolIO) || errors.Is(err, errSpoolDisabled) {
			return nil, err
		}
		return nil, bodyReadError(err)
	}
	return f, nil
}

func (s *uploadSpool) stage(ctx context.Context, body io.Reader, limit int64, holdSlot bool, readDeadline func()) (*stagedUpload, error) {
	if !s.config.Enabled {
		return nil, errSpoolDisabled
	}
	s.mu.Lock()
	if s.active >= spoolConcurrency {
		s.mu.Unlock()
		return nil, errSpoolBusy
	}
	s.active++
	s.mu.Unlock()
	reserved := false
	defer func() {
		if !reserved {
			s.mu.Lock()
			s.active--
			s.mu.Unlock()
		}
	}()

	file, err := os.CreateTemp(s.config.Dir, ".telegramdrive-spool-*")
	if err != nil {
		return nil, errSpoolIO
	}
	f := &stagedUpload{spool: s, file: file}
	// Unlink before reading the body, so the kernel reclaims data on restart.
	if err := os.Remove(file.Name()); err != nil {
		f.release()
		return nil, errSpoolIO
	}
	var key [32]byte
	rand.Read(key[:])
	f.block, err = aes.NewCipher(key[:])
	clear(key[:])
	if err != nil {
		f.release()
		return nil, err
	}
	var counter [aes.BlockSize]byte
	encrypt := cipher.NewCTR(f.block, counter[:])
	buf := make([]byte, spoolBuffer)
	for {
		if err := ctx.Err(); err != nil {
			f.release()
			return nil, err
		}
		readDeadline()
		n, readErr := io.ReadFull(body, buf)
		if readErr == io.ErrUnexpectedEOF && n > 0 {
			// A plain HTTP reader can return a short final buffer. Verified
			// readers still require Finish before the caller uses the file.
			readErr = io.EOF
		}
		if n > 0 {
			if int64(n) > limit-f.size {
				f.release()
				return nil, errStageSize
			}
			encrypt.XORKeyStream(buf[:n], buf[:n])
			if err := s.write(file, buf[:n], &f.size); err != nil {
				f.release()
				return nil, err
			}
		}
		if readErr == io.EOF {
			reserved, f.heldSlot = holdSlot, holdSlot
			return f, nil
		}
		if readErr != nil {
			f.release()
			return nil, bodyReadError(readErr)
		}
	}
}

var errStageSize = errors.New("staged upload exceeds the size limit")

func (s *uploadSpool) write(file *os.File, data []byte, size *int64) error {
	s.mu.Lock()
	defer s.mu.Unlock()
	n := int64(len(data))
	if n > s.config.MaxBytes-s.bytes || n > maxUploadSize-*size {
		return errSpoolFull
	}
	var stat unix.Statfs_t
	if err := unix.Fstatfs(int(file.Fd()), &stat); err != nil {
		return errSpoolIO
	}
	if stat.Bsize <= 0 || stat.Bavail < uint64((spoolFreeReserve+n)/int64(stat.Bsize)+2) {
		return errSpoolFull
	}
	written, err := file.Write(data)
	s.bytes += int64(written)
	*size += int64(written)
	if errors.Is(err, unix.ENOSPC) || errors.Is(err, unix.EDQUOT) {
		return errSpoolFull
	}
	if err != nil {
		return errSpoolIO
	}
	return nil
}
