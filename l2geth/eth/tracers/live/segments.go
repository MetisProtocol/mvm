package live

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"

	"github.com/MetisProtocol/mvm/l2geth/common"
	"github.com/MetisProtocol/mvm/l2geth/eth/tracers/native"
	"github.com/MetisProtocol/mvm/l2geth/log"
	"github.com/prometheus/tsdb/fileutil"
)

type manifest struct {
	Version int               `json:"version"`
	ChainID string            `json:"chainId"`
	Genesis common.Hash       `json:"genesisHash"`
	Tracer  native.CallConfig `json:"callTracer"`
	Base    Position          `json:"base"`
}

type checkpoint struct {
	Segment uint64   `json:"segment"`
	Offset  int64    `json:"offset"`
	Head    Position `json:"head"`
}

// All file operations are confined to startup and a single writer goroutine.
type segments struct {
	checkpoint
	path  string
	limit int64
	file  *os.File
	lock  fileutil.Releaser
	dirty bool
}

func openFiles(path string, limit int64, info manifest) (*segments, error) {
	if err := os.MkdirAll(path, 0700); err != nil {
		return nil, err
	}
	lock, _, err := fileutil.Flock(filepath.Join(path, "LOCK"))
	if err != nil {
		return nil, err
	}
	s := &segments{path: path, limit: limit, lock: lock}
	if err := s.restore(info); err != nil {
		s.close()
		return nil, err
	}
	return s, nil
}

func (s *segments) close() error {
	var err error
	if s.file != nil {
		err = s.file.Close()
	}
	return errors.Join(err, s.lock.Release())
}

func (s *segments) filename() string {
	return filepath.Join(s.path, fmt.Sprintf("trace-%06d.jsonl", s.Segment))
}

func (s *segments) restore(info manifest) error {
	data, err := os.ReadFile(filepath.Join(s.path, "manifest.json"))
	switch {
	case errors.Is(err, os.ErrNotExist):
		entries, err := os.ReadDir(s.path)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			// A crash before the first rename can leave the temporary
			// manifest behind, but never any published records.
			if entry.Name() != "LOCK" && (entry.Name() != "manifest.json.tmp" || !entry.Type().IsRegular()) {
				return errors.New("trace directory must be empty or contain an existing archive")
			}
		}
		if err := s.metadata("manifest.json", info); err != nil {
			return err
		}
	case err != nil:
		return err
	default:
		var saved manifest
		if err := json.Unmarshal(data, &saved); err != nil {
			return err
		}
		info.Base = saved.Base
		if saved != info {
			return errors.New("trace archive format, chain or tracer options differ")
		}
	}
	data, err = os.ReadFile(filepath.Join(s.path, "checkpoint.json"))
	if errors.Is(err, os.ErrNotExist) {
		// Only the first, empty segment can predate the initial checkpoint.
		// Older segments may have been moved off this volume. Never restart
		// numbering at one if a later segment remains.
		entries, err := os.ReadDir(s.path)
		if err != nil {
			return err
		}
		for _, entry := range entries {
			switch entry.Name() {
			case "LOCK", "manifest.json", "checkpoint.json.tmp", "trace-000001.jsonl":
			default:
				return errors.New("missing trace checkpoint in existing archive")
			}
		}
		s.Head = info.Base
		return s.rotate()
	}
	if err != nil {
		return err
	}
	if err := json.Unmarshal(data, &s.checkpoint); err != nil {
		return err
	}
	s.file, err = os.OpenFile(s.filename(), os.O_RDWR|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	size, err := s.file.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	if s.Offset < 0 || size < s.Offset {
		return errors.New("trace segment shorter than checkpoint")
	}
	if s.Offset > 0 {
		var last [1]byte
		if _, err := s.file.ReadAt(last[:], s.Offset-1); err != nil || last[0] != '\n' {
			return errors.New("invalid trace checkpoint offset")
		}
	}
	// A crash can leave complete rows beyond the last synced checkpoint.
	// Recover their heads without decoding or allocating entire call trees.
	reader := bufio.NewReader(io.NewSectionReader(s.file, s.Offset, size-s.Offset))
	for {
		line, err := reader.ReadBytes('\n')
		if err == io.EOF {
			if len(line) > 0 {
				log.Warn("Truncating incomplete trace record", "file", s.filename(), "offset", s.Offset)
				if err := s.file.Truncate(s.Offset); err != nil {
					return err
				}
				s.dirty = true
			}
			return s.flush()
		}
		if err != nil {
			return err
		}
		var row struct {
			Position
			Kind      string `json:"kind"`
			Canonical *bool  `json:"canonical"`
		}
		if err := json.Unmarshal(line, &row); err != nil {
			return fmt.Errorf("invalid trace row at %d: %w", s.Offset, err)
		}
		if err := s.advance(row.Kind, row.Position, row.Canonical); err != nil {
			return fmt.Errorf("invalid trace row at %d: %w", s.Offset, err)
		}
		s.Offset += int64(len(line))
		s.dirty = true
	}
}

// advance applies the same head rules on a new write and when recovering
// complete rows beyond the checkpoint. Side blocks and pauses never advance it.
func (s *segments) advance(kind string, pos Position, canonical *bool) error {
	switch kind {
	case "block":
		if canonical == nil {
			return errors.New("missing canonical flag")
		}
		if *canonical {
			s.Head = pos
		}
	case "pause":
	case "gap", "rewind":
		s.Head = pos
	default:
		return fmt.Errorf("unknown record kind %q", kind)
	}
	return nil
}

func (s *segments) append(r record) error {
	if r.Kind == "head" {
		if r.Position == s.Head {
			return nil
		}
		r.Kind = "rewind"
		if r.Number >= s.Head.Number {
			r.Kind = "gap"
		}
	}
	if r.Kind != "block" {
		r.Previous = &s.Head
	}
	data, err := json.Marshal(r)
	if err != nil {
		return err
	}
	data = append(data, '\n')
	if s.Offset > 0 && s.Offset+int64(len(data)) > s.limit {
		if err := s.rotate(); err != nil {
			return err
		}
	}
	if _, err := s.file.Write(data); err != nil {
		return err
	}
	s.Offset += int64(len(data))
	s.dirty = true
	return s.advance(r.Kind, r.Position, r.Canonical)
}

func (s *segments) rotate() error {
	if s.file != nil {
		if err := s.file.Sync(); err != nil {
			return err
		}
		if err := s.file.Close(); err != nil {
			return err
		}
	}
	s.Segment++
	s.Offset = 0
	// Publish the new checkpoint before appending any rows. The only possible
	// leftover from an interrupted rotation is an empty next segment.
	f, err := os.OpenFile(s.filename(), os.O_CREATE|os.O_RDWR|os.O_APPEND, 0600)
	if err != nil {
		return err
	}
	s.file = f
	size, err := s.file.Seek(0, io.SeekEnd)
	if err != nil {
		return err
	}
	if size != 0 {
		return fmt.Errorf("unexpected data in next trace segment %s", s.filename())
	}
	s.dirty = true
	return s.flush()
}

func (s *segments) flush() error {
	if !s.dirty {
		return nil
	}
	if err := s.file.Sync(); err != nil {
		return err
	}
	if err := s.metadata("checkpoint.json", s.checkpoint); err != nil {
		return err
	}
	s.dirty = false
	return nil
}

func (s *segments) metadata(name string, value any) error {
	path := filepath.Join(s.path, name)
	// Replace a stale temporary file without following links or truncating
	// a file that may also be referenced by a published name.
	tmp := path + ".tmp"
	if err := os.Remove(tmp); err != nil && !errors.Is(err, os.ErrNotExist) {
		return err
	}
	f, err := os.OpenFile(tmp, os.O_CREATE|os.O_WRONLY|os.O_EXCL, 0600)
	if err != nil {
		return err
	}
	defer os.Remove(f.Name())
	if err = json.NewEncoder(f).Encode(value); err == nil {
		err = f.Sync()
	}
	if err = errors.Join(err, f.Close()); err != nil {
		return err
	}
	if err = os.Rename(f.Name(), path); err != nil {
		return err
	}
	dir, err := fileutil.OpenDir(s.path)
	if err != nil {
		return err
	}
	defer dir.Close()
	return dir.Sync()
}
