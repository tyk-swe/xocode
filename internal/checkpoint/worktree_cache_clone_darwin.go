//go:build darwin

package checkpoint

import (
	"context"
	"errors"

	"golang.org/x/sys/unix"
)

func cloneDirCoW(ctx context.Context, src, dst string) error {
	if err := ctx.Err(); err != nil {
		return err
	}
	err := unix.Clonefile(src, dst, unix.CLONE_NOFOLLOW)
	if err == nil {
		return nil
	}
	if errors.Is(err, unix.EXDEV) || errors.Is(err, unix.ENOTSUP) || errors.Is(err, unix.EOPNOTSUPP) || errors.Is(err, unix.EINVAL) || errors.Is(err, unix.ENOSYS) {
		return fmtCloneUnsupported(err)
	}
	return err
}

func lstatIndexEntry(path string) (indexFileStat, error) {
	var st unix.Stat_t
	if err := unix.Lstat(path, &st); err != nil {
		return indexFileStat{}, err
	}
	return indexFileStat{
		ctimeSec:  uint32(st.Ctim.Sec),
		ctimeNsec: uint32(st.Ctim.Nsec),
		mtimeSec:  uint32(st.Mtim.Sec),
		mtimeNsec: uint32(st.Mtim.Nsec),
		dev:       uint32(st.Dev),
		ino:       uint32(st.Ino),
		uid:       uint32(st.Uid),
		gid:       uint32(st.Gid),
		size:      uint32(st.Size),
	}, nil
}
