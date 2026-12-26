package testselect

import (
	"archive/tar"
	"bytes"
	"compress/gzip"
	"embed"
	"errors"
	"fmt"
	"io"
	"io/fs"
	"strings"
)

//go:generate sh ../../hack/build-tests-helper.sh
//go:embed helperbin
var helpers embed.FS

// The kit's modes. In every one the job's own command runs the tests.
const (
	Record  = "record"  // every test runs, and what each ran is written down
	Compare = "compare" // every test runs; what would be skipped is checked
	Skip    = "select"  // tests the change can't affect are skipped
)

// ErrNoHelper says this fleetci has no helper for the VM.
var ErrNoHelper = errors.New("no tests helper")

// Kit is the folder a job gets, as a tar.gz: the tools' adapters, the helper for
// the architecture uname -m names, and what they work from. A tool finds its
// adapter with the folder on its path: pytest, on PYTHONPATH.
func Kit(machine, mode string, evidence []byte, rerun []string) ([]byte, error) {
	arch := map[string]string{"x86_64": "amd64", "aarch64": "arm64", "arm64": "arm64"}[strings.TrimSpace(machine)]
	z, err := fs.ReadFile(helpers, "helperbin/fleetci-tests-"+arch+".gz")
	if err != nil {
		return nil, fmt.Errorf("%w for %q in this fleetci (go generate ./internal/testselect)", ErrNoHelper, strings.TrimSpace(machine))
	}
	r, err := gzip.NewReader(bytes.NewReader(z))
	if err != nil {
		return nil, err
	}
	helper, err := io.ReadAll(r)
	if err != nil {
		return nil, err
	}
	var out bytes.Buffer
	pack, _ := gzip.NewWriterLevel(&out, gzip.BestSpeed)
	w := tar.NewWriter(pack)
	for _, f := range []struct {
		name string
		data []byte
		mode int64
	}{
		{"fleetci_pytest.py", PytestPlugin, 0o644},
		{"fleetci_pytest-1.dist-info/METADATA", []byte("Metadata-Version: 2.1\nName: fleetci-pytest\nVersion: 1\n"), 0o644},
		{"fleetci_pytest-1.dist-info/entry_points.txt", []byte("[pytest11]\nfleetci = fleetci_pytest\n"), 0o644},
		{"fleetci-tests", helper, 0o755},
		{"evidence", evidence, 0o644},
		{"rerun", []byte(strings.Join(rerun, "\n")), 0o644},
		{"mode", []byte(mode), 0o644},
	} {
		if err := w.WriteHeader(&tar.Header{Name: f.name, Mode: f.mode, Size: int64(len(f.data))}); err != nil {
			return nil, err
		}
		if _, err := w.Write(f.data); err != nil {
			return nil, err
		}
	}
	if err := errors.Join(w.Close(), pack.Close()); err != nil {
		return nil, err
	}
	return out.Bytes(), nil
}
