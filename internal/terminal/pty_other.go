//go:build !unix && !windows

package terminal

func (defaultSpawner) Spawn(SpawnOptions) (Process, error) {
	return nil, ErrUnsupportedPlatform
}
