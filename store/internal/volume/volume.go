package volume

import (
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"sync"
	"sync/atomic"

	"haystack-store/internal/needle"
)

var ErrNotFound = errors.New("photo not found or deleted")

type Record struct {
	VolumeID int   `json:"volume"`
	Offset   int64 `json:"offset"`
	Length   int64 `json:"length"`
}

type Store struct {
	mu           sync.RWMutex
	dataDir      string
	volPath      string
	file         *os.File
	writeOffset  int64
	totalBytes   int64
	deletedBytes int64
	index        map[string]Record

	readsTotal   atomic.Uint64
	diskOpsTotal atomic.Uint64
	writesTotal  atomic.Uint64
	deletesTotal atomic.Uint64
}

func Open(dataDir string) (*Store, error) {
	if err := os.MkdirAll(dataDir, 0o755); err != nil {
		return nil, err
	}

	// Clean up any leftover temp file from an interrupted compaction
	_ = os.Remove(filepath.Join(dataDir, "vol_0.compact.dat"))

	volPath := filepath.Join(dataDir, "vol_0.dat")
	f, err := os.OpenFile(volPath, os.O_CREATE|os.O_RDWR, 0o644)
	if err != nil {
		return nil, err
	}

	s := &Store{
		dataDir: dataDir,
		volPath: volPath,
		file:    f,
		index:   make(map[string]Record),
	}

	if err := s.recover(); err != nil {
		_ = f.Close()
		return nil, err
	}
	return s, nil
}

func (s *Store) Close() error {
	s.mu.Lock()
	defer s.mu.Unlock()
	if s.file != nil {
		return s.file.Close()
	}
	return nil
}

// recover scans vol_0.dat sequentially from byte 0 to rebuild the in-memory index
// and truncates any incomplete trailing needle left behind by an abrupt crash.
func (s *Store) recover() error {
	var offset int64
	hdr := make([]byte, needle.HeaderSize)

	for {
		n, err := s.file.ReadAt(hdr, offset)
		if err == io.EOF && n == 0 {
			break
		}
		if err != nil && !errors.Is(err, io.EOF) {
			return err
		}
		if n < needle.HeaderSize {
			if truncErr := s.file.Truncate(offset); truncErr != nil {
				return truncErr
			}
			break
		}

		_, idLen, _, dataLen, err := needle.DecodeHeader(hdr)
		if err != nil {
			if truncErr := s.file.Truncate(offset); truncErr != nil {
				return truncErr
			}
			break
		}

		totalLen := int64(needle.HeaderSize + idLen + int(dataLen) + needle.FooterSize)
		raw := make([]byte, totalLen)
		if _, err := io.ReadFull(io.NewSectionReader(s.file, offset, totalLen), raw); err != nil {
			if truncErr := s.file.Truncate(offset); truncErr != nil {
				return truncErr
			}
			break
		}

		photoID, sizeByte, flags, _, err := needle.VerifyAndExtract(raw)
		if err != nil {
			if truncErr := s.file.Truncate(offset); truncErr != nil {
				return truncErr
			}
			break
		}

		key := photoID + ":" + needle.ByteToSize(sizeByte)
		if flags == needle.FlagActive {
			if old, exists := s.index[key]; exists {
				s.deletedBytes += old.Length
			}
			s.index[key] = Record{VolumeID: 0, Offset: offset, Length: totalLen}
		} else if flags == needle.FlagDeleted {
			if old, exists := s.index[key]; exists {
				s.deletedBytes += old.Length
				delete(s.index, key)
			}
			s.deletedBytes += totalLen
		}

		offset += totalLen
	}

	s.writeOffset = offset
	s.totalBytes = offset
	return nil
}

func (s *Store) Put(photoID, size string, data []byte) (Record, error) {
	sizeByte, err := needle.SizeToByte(size)
	if err != nil {
		return Record{}, err
	}

	raw, err := needle.Encode(photoID, sizeByte, needle.FlagActive, data)
	if err != nil {
		return Record{}, err
	}

	s.mu.Lock()
	defer s.mu.Unlock()

	if _, err := s.file.WriteAt(raw, s.writeOffset); err != nil {
		return Record{}, err
	}
	if err := s.file.Sync(); err != nil {
		return Record{}, err
	}

	rec := Record{
		VolumeID: 0,
		Offset:   s.writeOffset,
		Length:   int64(len(raw)),
	}

	key := photoID + ":" + size
	if old, exists := s.index[key]; exists {
		s.deletedBytes += old.Length
	}
	s.index[key] = rec
	s.writeOffset += rec.Length
	s.totalBytes += rec.Length
	s.writesTotal.Add(1)

	return rec, nil
}

func (s *Store) Get(photoID, size string) ([]byte, error) {
	if _, err := needle.SizeToByte(size); err != nil {
		return nil, err
	}

	s.mu.RLock()
	rec, ok := s.index[photoID+":"+size]
	if !ok {
		s.mu.RUnlock()
		return nil, ErrNotFound
	}

	// Single pread syscall at exact byte offset while holding RLock
	raw := make([]byte, rec.Length)
	_, err := s.file.ReadAt(raw, rec.Offset)
	s.mu.RUnlock()

	s.readsTotal.Add(1)
	s.diskOpsTotal.Add(1)

	if err != nil {
		return nil, err
	}

	_, _, flags, data, err := needle.VerifyAndExtract(raw)
	if err != nil {
		return nil, err
	}
	if flags == needle.FlagDeleted {
		return nil, ErrNotFound
	}
	return data, nil
}

func (s *Store) Delete(photoID string) error {
	tombFull, err := needle.Encode(photoID, needle.SizeFull, needle.FlagDeleted, nil)
	if err != nil {
		return err
	}
	tombThumb, err := needle.Encode(photoID, needle.SizeThumb, needle.FlagDeleted, nil)
	if err != nil {
		return err
	}

	combined := append(tombFull, tombThumb...)

	s.mu.Lock()
	defer s.mu.Unlock()

	if _, err := s.file.WriteAt(combined, s.writeOffset); err != nil {
		return err
	}
	if err := s.file.Sync(); err != nil {
		return err
	}

	for _, sz := range []string{"full", "thumb"} {
		key := photoID + ":" + sz
		if old, exists := s.index[key]; exists {
			s.deletedBytes += old.Length
			delete(s.index, key)
		}
	}

	added := int64(len(combined))
	s.writeOffset += added
	s.totalBytes += added
	s.deletedBytes += added
	s.deletesTotal.Add(1)
	return nil
}

// Compact rewrites active needles into a fresh volume file and swaps atomically.
func (s *Store) Compact() error {
	s.mu.Lock()
	defer s.mu.Unlock()

	compactPath := filepath.Join(s.dataDir, "vol_0.compact.dat")
	cf, err := os.OpenFile(compactPath, os.O_CREATE|os.O_TRUNC|os.O_RDWR, 0o644)
	if err != nil {
		return err
	}

	newIndex := make(map[string]Record, len(s.index))
	var newOffset int64

	for key, rec := range s.index {
		raw := make([]byte, rec.Length)
		if _, err := s.file.ReadAt(raw, rec.Offset); err != nil {
			_ = cf.Close()
			_ = os.Remove(compactPath)
			return fmt.Errorf("compact read failed: %w", err)
		}
		if _, err := cf.WriteAt(raw, newOffset); err != nil {
			_ = cf.Close()
			_ = os.Remove(compactPath)
			return fmt.Errorf("compact write failed: %w", err)
		}
		newIndex[key] = Record{
			VolumeID: 0,
			Offset:   newOffset,
			Length:   rec.Length,
		}
		newOffset += rec.Length
	}

	if err := cf.Sync(); err != nil {
		_ = cf.Close()
		_ = os.Remove(compactPath)
		return err
	}

	// Windows cannot rename over a file that is still open, so close both
	// handles first, swap, then reopen the live volume.
	_ = cf.Close()
	_ = s.file.Close()

	if err := os.Rename(compactPath, s.volPath); err != nil {
		// Swap failed: reopen the original volume so the store keeps working.
		if f, openErr := os.OpenFile(s.volPath, os.O_RDWR, 0o644); openErr == nil {
			s.file = f
		}
		_ = os.Remove(compactPath)
		return err
	}

	f, err := os.OpenFile(s.volPath, os.O_RDWR, 0o644)
	if err != nil {
		return err
	}
	s.file = f
	s.index = newIndex
	s.writeOffset = newOffset
	s.totalBytes = newOffset
	s.deletedBytes = 0
	return nil
}

type Stats struct {
	ReadsTotal    uint64
	DiskOpsTotal  uint64
	WritesTotal   uint64
	DeletesTotal  uint64
	ActiveNeedles int
	TotalBytes    int64
	DeletedBytes  int64
}

func (s *Store) Stats() Stats {
	s.mu.RLock()
	active := len(s.index)
	total := s.totalBytes
	deleted := s.deletedBytes
	s.mu.RUnlock()

	return Stats{
		ReadsTotal:    s.readsTotal.Load(),
		DiskOpsTotal:  s.diskOpsTotal.Load(),
		WritesTotal:   s.writesTotal.Load(),
		DeletesTotal:  s.deletesTotal.Load(),
		ActiveNeedles: active,
		TotalBytes:    total,
		DeletedBytes:  deleted,
	}
}
