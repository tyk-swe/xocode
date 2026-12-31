package store

import "golang.org/x/sys/unix"

func statfsFragmentSize(*unix.Statfs_t) int64 { return 0 }
