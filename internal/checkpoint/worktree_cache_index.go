package checkpoint

import (
	"bytes"
	"crypto/sha1"
	"crypto/sha256"
	"encoding/binary"
	"errors"
	"fmt"
	"os"
	"path/filepath"
)

type indexFileStat struct {
	ctimeSec  uint32
	ctimeNsec uint32
	mtimeSec  uint32
	mtimeNsec uint32
	dev       uint32
	ino       uint32
	uid       uint32
	gid       uint32
	size      uint32
}

const (
	gitIndexHeaderSize    = 12
	gitIndexModeMask      = 0o170000
	gitIndexModeRegular   = 0o100000
	gitIndexModeSymlink   = 0o120000
	gitIndexModeGitlink   = 0o160000
	gitIndexFlagExtended  = 0x4000
	gitIndexFlagNameMask  = 0x0fff
	gitIndexExtSkipWorktr = 0x4000
	gitIndexExtIntentAdd  = 0x2000
)

func rewriteIndexStats(srcIndexPath, dstIndexPath, worktreeDir string, hashLen int) error {
	if hashLen != sha1.Size && hashLen != sha256.Size {
		return fmt.Errorf("checkpoint worktree cache: unsupported index hash length %d", hashLen)
	}
	data, err := os.ReadFile(srcIndexPath)
	if err != nil {
		return fmt.Errorf("checkpoint worktree cache: read index: %w", err)
	}
	if err := rewriteIndexStatsBytes(data, worktreeDir, hashLen); err != nil {
		return err
	}
	tmpPath := dstIndexPath + ".tmp"
	if err := os.WriteFile(tmpPath, data, 0o644); err != nil {
		return fmt.Errorf("checkpoint worktree cache: write rewritten index: %w", err)
	}
	if err := os.Rename(tmpPath, dstIndexPath); err != nil {
		_ = os.Remove(tmpPath)
		return fmt.Errorf("checkpoint worktree cache: rename rewritten index: %w", err)
	}
	return nil
}

func rewriteIndexStatsBytes(data []byte, worktreeDir string, hashLen int) error {
	if len(data) < gitIndexHeaderSize+hashLen {
		return errors.New("checkpoint worktree cache: truncated git index")
	}
	if string(data[:4]) != "DIRC" {
		return errors.New("checkpoint worktree cache: invalid git index signature")
	}
	bodyLen := len(data) - hashLen
	if !verifyIndexChecksum(data[:bodyLen], data[bodyLen:], hashLen) {
		return errors.New("checkpoint worktree cache: git index checksum mismatch")
	}

	version := binary.BigEndian.Uint32(data[4:8])
	if version < 2 || version > 4 {
		return fmt.Errorf("checkpoint worktree cache: unsupported git index version %d", version)
	}
	entryCount := binary.BigEndian.Uint32(data[8:12])

	fixedSize := 40 + hashLen + 2
	offset := gitIndexHeaderSize
	var prevPath []byte

	for i := uint32(0); i < entryCount; i++ {
		entryStart := offset
		if entryStart+fixedSize > bodyLen {
			return errors.New("checkpoint worktree cache: truncated git index entry")
		}
		mode := binary.BigEndian.Uint32(data[entryStart+24 : entryStart+28])
		flags := binary.BigEndian.Uint16(data[entryStart+40+hashLen : entryStart+fixedSize])
		offset += fixedSize

		var extFlags uint16
		if version >= 3 && (flags&gitIndexFlagExtended) != 0 {
			if offset+2 > bodyLen {
				return errors.New("checkpoint worktree cache: truncated extended index flags")
			}
			extFlags = binary.BigEndian.Uint16(data[offset : offset+2])
			offset += 2
		}

		var entryPath string
		if version == 4 {
			stripLen, n, err := decodeGitVarint(data[offset:bodyLen])
			if err != nil {
				return err
			}
			offset += n
			nulIdx := bytes.IndexByte(data[offset:bodyLen], 0)
			if nulIdx < 0 {
				return errors.New("checkpoint worktree cache: unterminated v4 index path")
			}
			if int(stripLen) > len(prevPath) {
				return errors.New("checkpoint worktree cache: invalid v4 prefix length")
			}
			suffix := data[offset : offset+nulIdx]
			combined := make([]byte, len(prevPath)-int(stripLen)+len(suffix))
			copy(combined, prevPath[:len(prevPath)-int(stripLen)])
			copy(combined[len(prevPath)-int(stripLen):], suffix)
			prevPath = combined
			entryPath = string(combined)
			offset += nulIdx + 1
		} else {
			nameLen := int(flags & gitIndexFlagNameMask)
			var rawPath []byte
			if nameLen < gitIndexFlagNameMask {
				if offset+nameLen >= bodyLen {
					return errors.New("checkpoint worktree cache: truncated index path")
				}
				rawPath = data[offset : offset+nameLen]
				offset += nameLen
			} else {
				nulIdx := bytes.IndexByte(data[offset:bodyLen], 0)
				if nulIdx < 0 {
					return errors.New("checkpoint worktree cache: unterminated long index path")
				}
				rawPath = data[offset : offset+nulIdx]
				offset += nulIdx
			}
			entryPath = string(rawPath)
			// Git pads v2/v3 index entries with 1 to 8 NUL bytes to an 8-byte boundary.
			entryLen := offset - entryStart
			pad := 8 - (entryLen % 8)
			if offset+pad > bodyLen {
				return errors.New("checkpoint worktree cache: truncated index entry padding")
			}
			offset += pad
		}

		if extFlags&(gitIndexExtSkipWorktr|gitIndexExtIntentAdd) != 0 {
			continue
		}
		fileType := mode & gitIndexModeMask
		if fileType == gitIndexModeGitlink {
			continue
		}
		if fileType != gitIndexModeRegular && fileType != gitIndexModeSymlink {
			continue
		}

		st, err := lstatIndexEntry(filepath.Join(worktreeDir, filepath.FromSlash(entryPath)))
		if err != nil {
			return fmt.Errorf("checkpoint worktree cache: lstat %q: %w", entryPath, err)
		}
		binary.BigEndian.PutUint32(data[entryStart+0:entryStart+4], st.ctimeSec)
		binary.BigEndian.PutUint32(data[entryStart+4:entryStart+8], st.ctimeNsec)
		binary.BigEndian.PutUint32(data[entryStart+8:entryStart+12], st.mtimeSec)
		binary.BigEndian.PutUint32(data[entryStart+12:entryStart+16], st.mtimeNsec)
		binary.BigEndian.PutUint32(data[entryStart+16:entryStart+20], st.dev)
		binary.BigEndian.PutUint32(data[entryStart+20:entryStart+24], st.ino)
		binary.BigEndian.PutUint32(data[entryStart+28:entryStart+32], st.uid)
		binary.BigEndian.PutUint32(data[entryStart+32:entryStart+36], st.gid)
		binary.BigEndian.PutUint32(data[entryStart+36:entryStart+40], st.size)
	}

	writeIndexChecksum(data[:bodyLen], data[bodyLen:], hashLen)
	return nil
}

func verifyIndexChecksum(body, want []byte, hashLen int) bool {
	if hashLen == sha256.Size {
		sum := sha256.Sum256(body)
		return bytes.Equal(sum[:], want)
	}
	sum := sha1.Sum(body)
	return bytes.Equal(sum[:], want)
}

func writeIndexChecksum(body, dst []byte, hashLen int) {
	if hashLen == sha256.Size {
		sum := sha256.Sum256(body)
		copy(dst, sum[:])
		return
	}
	sum := sha1.Sum(body)
	copy(dst, sum[:])
}

func decodeGitVarint(buf []byte) (uint64, int, error) {
	if len(buf) == 0 {
		return 0, 0, errors.New("checkpoint worktree cache: truncated varint")
	}
	val := uint64(buf[0] & 0x7f)
	i := 0
	for buf[i]&0x80 != 0 {
		i++
		if i >= len(buf) || i >= 10 {
			return 0, 0, errors.New("checkpoint worktree cache: invalid varint")
		}
		val = ((val + 1) << 7) | uint64(buf[i]&0x7f)
	}
	return val, i + 1, nil
}
