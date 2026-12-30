package publisher

import (
	"fmt"
	"io"
	"log/slog"
	"os"
	"path/filepath"
	"strings"

	"github.com/solarhell/geoip/internal/geoindex"
	"github.com/solarhell/geoip/internal/provider"
)

// SelectBestOptions configures multi-source freshest-wins artifact selection.
type SelectBestOptions struct {
	// CandidateDirs lists candidate source directories in priority order
	// (e.g. official MaxMind first, then community mirrors). Priority breaks
	// ties when two valid MMDB files have identical BuildEpoch.
	CandidateDirs []string
	// OutDir is the destination data directory. Existing valid files in OutDir
	// are also evaluated so a stale candidate never downgrades an installed file.
	OutDir string
	// Validate validates a candidate file before considering it (defaults to provider.ValidateFile).
	Validate func(logicalName, path string) error
	// ReadEpoch extracts BuildEpoch from an MMDB file (defaults to readMMDBMeta).
	ReadEpoch func(path string) (int64, error)
	Logger    *slog.Logger
}

// SelectedFile reports the winning source for one logical artifact.
type SelectedFile struct {
	Name       string
	SourcePath string
	BuildEpoch int64
	Updated    bool
}

// SelectBestCandidates evaluates all candidate directories plus existing files in
// OutDir, validates each candidate, picks the freshest valid MMDB (highest BuildEpoch;
// tie-broken by CandidateDirs order) and first valid XDB, and atomically installs
// winners into OutDir.
func SelectBestCandidates(opts SelectBestOptions) ([]SelectedFile, error) {
	outDir := strings.TrimSpace(opts.OutDir)
	if outDir == "" {
		return nil, fmt.Errorf("select-best: out dir is required")
	}
	if err := os.MkdirAll(outDir, 0o755); err != nil {
		return nil, fmt.Errorf("select-best: mkdir %s: %w", outDir, err)
	}
	validate := opts.Validate
	if validate == nil {
		validate = provider.ValidateFile
	}
	readEpoch := opts.ReadEpoch
	if readEpoch == nil {
		readEpoch = func(path string) (int64, error) {
			_, epoch, err := readMMDBMeta(path)
			return epoch, err
		}
	}
	log := opts.Logger
	if log == nil {
		log = slog.Default()
	}

	var results []SelectedFile
	for _, spec := range geoindex.AllSpecs() {
		destPath := filepath.Join(outDir, spec.Name)
		bestPath := ""
		bestEpoch := int64(-1)
		bestIsExisting := false

		// Baseline: keep existing valid file in OutDir so stale mirrors never downgrade it.
		if st, err := os.Stat(destPath); err == nil && st.Mode().IsRegular() {
			if err := validate(spec.Name, destPath); err == nil {
				if spec.Kind == "mmdb" {
					if ep, epErr := readEpoch(destPath); epErr == nil {
						bestPath = destPath
						bestEpoch = ep
						bestIsExisting = true
					}
				} else {
					bestPath = destPath
					bestEpoch = 0
					bestIsExisting = true
				}
			}
		}

		for _, dir := range opts.CandidateDirs {
			candPath := filepath.Join(dir, spec.Name)
			st, err := os.Stat(candPath)
			if err != nil || !st.Mode().IsRegular() {
				continue
			}
			if err := validate(spec.Name, candPath); err != nil {
				log.Warn("ignoring invalid candidate artifact", "file", spec.Name, "path", candPath, "error", err)
				continue
			}
			if spec.Kind == "mmdb" {
				ep, err := readEpoch(candPath)
				if err != nil {
					log.Warn("ignoring candidate with unreadable mmdb metadata", "file", spec.Name, "path", candPath, "error", err)
					continue
				}
				if bestPath == "" || ep > bestEpoch {
					bestPath = candPath
					bestEpoch = ep
					bestIsExisting = false
				}
			} else {
				// For XDB (no build_epoch header), first valid candidate in priority order wins.
				if bestPath == "" || bestIsExisting {
					bestPath = candPath
					bestEpoch = 0
					bestIsExisting = false
					break
				}
			}
		}

		if bestPath == "" {
			continue
		}

		updated := false
		if bestPath != destPath {
			sameContent := false
			if existingSum, _, err := sha256File(destPath); err == nil {
				if candSum, _, err := sha256File(bestPath); err == nil && existingSum == candSum {
					sameContent = true
				}
			}
			if !sameContent {
				if err := copyFileAtomic(bestPath, destPath); err != nil {
					return nil, fmt.Errorf("select-best: install %s: %w", spec.Name, err)
				}
				updated = true
				log.Info("selected freshest artifact", "file", spec.Name, "from", bestPath, "build_epoch", bestEpoch)
			}
		}
		results = append(results, SelectedFile{
			Name:       spec.Name,
			SourcePath: bestPath,
			BuildEpoch: bestEpoch,
			Updated:    updated,
		})
	}
	return results, nil
}

func copyFileAtomic(src, dst string) error {
	in, err := os.Open(src)
	if err != nil {
		return err
	}
	defer in.Close()

	tmp, err := os.CreateTemp(filepath.Dir(dst), "."+filepath.Base(dst)+".tmp-*")
	if err != nil {
		return err
	}
	tmpPath := tmp.Name()
	cleanup := true
	defer func() {
		if cleanup {
			_ = os.Remove(tmpPath)
		}
	}()

	if _, err := io.Copy(tmp, in); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Chmod(0o644); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Sync(); err != nil {
		_ = tmp.Close()
		return err
	}
	if err := tmp.Close(); err != nil {
		return err
	}
	if err := os.Rename(tmpPath, dst); err != nil {
		return err
	}
	cleanup = false
	return nil
}
