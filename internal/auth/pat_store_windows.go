//go:build windows

package auth

import "os"

func checkFileMode(_ os.FileInfo, _ os.FileMode) error {
	return nil
}

func readFileNoFollow(path string) ([]byte, error) {
	return os.ReadFile(path)
}

func scrubFileNoFollow(path string) error {
	f, err := os.OpenFile(path, os.O_WRONLY, 0)
	if err != nil {
		return err
	}
	defer f.Close()
	return scrubOpenFile(f)
}

func checkFileOwnership(_ os.FileInfo, _, _ uint32) error {
	return nil
}

func checkFileOwnerEUID(_ os.FileInfo) error {
	return nil
}
