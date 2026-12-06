package execjob

import (
	"encoding/json"
	"os"
	"path/filepath"

	"github.com/SaadoGit/ciproxy/internal/wire"
)

// WriteResult writes r as dir/ciproxy-result.json (wire.ResultFile), atomically
// (temp file then rename), mode 0644. Run calls it for every outcome; it is
// exported for callers that must write a result themselves.
func WriteResult(dir string, r wire.Result) error {
	b, err := json.Marshal(r)
	if err != nil {
		return err
	}
	f, err := os.CreateTemp(dir, ".ciproxy-result-*")
	if err != nil {
		return err
	}
	tmp := f.Name()
	_, err = f.Write(append(b, '\n'))
	if err == nil {
		err = f.Sync()
	}
	if cerr := f.Close(); err == nil {
		err = cerr
	}
	if err == nil {
		err = os.Chmod(tmp, 0o644)
	}
	if err == nil {
		err = os.Rename(tmp, filepath.Join(dir, wire.ResultFile))
	}
	if err != nil {
		os.Remove(tmp)
	}
	return err
}
