//go:build !(linux || darwin)

package importer

func tempDirAvailableBytes(string) (uint64, bool, error) {
	return 0, false, nil
}
