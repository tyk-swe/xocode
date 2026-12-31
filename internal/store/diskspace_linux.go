package store

import "golang.org/x/sys/unix"

func statfsFragmentSize(st *unix.Statfs_t) int64 { return int64(st.Frsize) }
