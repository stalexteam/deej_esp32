package deej

import (
	"os"
	"path/filepath"
	"testing"
)

func TestReleaseLogSizeIsLimited(t *testing.T) {
	directory := t.TempDir()

	// a log left by an older version
	path := filepath.Join(directory, logFilename)
	if err := os.WriteFile(path, nil, 0644); err != nil {
		t.Fatal(err)
	}
	if err := os.Truncate(path, 200*1024*1024); err != nil {
		t.Fatal(err)
	}

	output, err := newLogFile(path)
	if err != nil {
		t.Fatal(err)
	}
	defer output.Close()

	// enough to exceed the limit of all files together
	data := make([]byte, 1024*1024)
	for i := 0; i < logMaxSizeMB*(logMaxBackups+3); i++ {
		if _, err := output.Write(data); err != nil {
			t.Fatal(err)
		}
	}

	// old files are removed in the background
	eventually(t, "old logs to be removed", func() bool {
		files, err := os.ReadDir(directory)
		if err != nil {
			t.Fatal(err)
		}

		total := int64(0)
		for _, file := range files {
			if info, err := file.Info(); err == nil {
				total += info.Size()
			}
		}

		return total > 0 && total <= logMaxSizeMB*(logMaxBackups+1)*1024*1024
	})
}
