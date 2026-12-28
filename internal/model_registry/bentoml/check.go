package bentoml

import (
	"context"
	"encoding/json"
	"fmt"
	"io/fs"
	"os"
	"path/filepath"
	"regexp"
	"sort"
	"strconv"
	"strings"

	"github.com/pkg/errors"
	"gopkg.in/yaml.v3"

	"github.com/neutree-ai/neutree/internal/model_registry/modelmeta"
)

type Severity string

const (
	SeverityError   Severity = "error"
	SeverityWarning Severity = "warning"
)

// Problem codes. Clients branch on these, so they are part of the API.
const (
	ProblemEmpty            = "empty"
	ProblemSymlink          = "symlink"
	ProblemHFCacheLayout    = "hf_cache_layout"
	ProblemConfigInvalid    = "config_invalid"
	ProblemIndexInvalid     = "index_invalid"
	ProblemShardMissing     = "shard_missing"
	ProblemShardTruncated   = "shard_truncated"
	ProblemShardInvalid     = "shard_invalid"
	ProblemGGUFSplitMissing = "gguf_split_missing"
	ProblemModelYAMLInvalid = "model_yaml_invalid"
	ProblemCheckTimeout     = "check_timeout"
	ProblemUnreadable       = "unreadable"
	ProblemTempFiles        = "temp_files"
	ProblemNoKnownWeights   = "no_known_weights"
	ProblemConfigMissing    = "config_missing"
	ProblemTokenizerMissing = "tokenizer_missing"
)

type Problem struct {
	Severity Severity `json:"severity"`
	Code     string   `json:"code"`
	Message  string   `json:"message"`
	Path     string   `json:"path,omitempty"`
}

type ModelFormat string

const (
	FormatSafetensors ModelFormat = "safetensors"
	FormatGGUF        ModelFormat = "gguf"
	FormatStrata      ModelFormat = "strata"
	FormatBin         ModelFormat = "bin"
	FormatUnknown     ModelFormat = "unknown"
)

// DirReport is what a structure check found in one candidate model directory.
type DirReport struct {
	Format    ModelFormat
	SizeBytes int64
	FileCount int
	Problems  []Problem
}

// Ready reports whether nothing found blocks an import.
func (r *DirReport) Ready() bool {
	for _, p := range r.Problems {
		if p.Severity == SeverityError {
			return false
		}
	}

	return true
}

func (r *DirReport) Warnings() []Problem {
	return withSeverity(r.Problems, SeverityWarning)
}

func withSeverity(problems []Problem, severity Severity) []Problem {
	var out []Problem

	for _, p := range problems {
		if p.Severity == severity {
			out = append(out, p)
		}
	}

	return out
}

func (r *DirReport) add(severity Severity, code, path, format string, args ...any) {
	r.Problems = append(r.Problems, Problem{Severity: severity, Code: code, Path: path, Message: fmt.Sprintf(format, args...)})
}

type CheckOptions struct {
	// Deep opens every safetensors shard to compare its size with its header.
	// Listing skips it; import always sets it.
	Deep bool
}

const (
	snapshotsDirName     = "snapshots"
	configFileName       = "config.json"
	safetensorsIndexName = "model.safetensors.index.json"
)

var (
	// rsync writes into ".<name>.XXXXXX" next to the final file.
	rsyncTempName  = regexp.MustCompile(`^\..+\.[A-Za-z0-9]{6}$`)
	ggufSplitName  = regexp.MustCompile(`^(.+)-(\d{5})-of-(\d{5})\.gguf$`)
	pytorchBinName = regexp.MustCompile(`^pytorch_model.*\.bin$`)
	tokenizerFiles = []string{"tokenizer.json", "tokenizer.model", "tokenizer_config.json"}
)

type walkResult struct {
	symlinks      []string
	snapshotLinks int
	snapshotFiles int
	hasSnapshots  bool
	tempFiles     []string
	safetensors   []walkedFile
	bins          []string
	topLevelFiles map[string]struct{}
	ggufs         []string
	stratas       []string
}

type walkedFile struct {
	rel  string
	size int64
}

// CheckModelDir inspects a model directory without changing it. It only blocks
// what cannot work after import; anything merely unusual is a warning. An error
// is returned only when the directory itself cannot be read.
func CheckModelDir(ctx context.Context, dir string, opts CheckOptions) (*DirReport, error) {
	report := &DirReport{Format: FormatUnknown}

	walked, err := walkModelDir(ctx, dir, report)
	if err != nil {
		return nil, err
	}

	hfCache := walked.hasSnapshots && walked.snapshotLinks > 0 && walked.snapshotFiles == 0

	switch {
	case hfCache:
		report.add(SeverityError, ProblemHFCacheLayout, "",
			"this is a Hugging Face cache directory (snapshots/ holds only symlinks); "+
				"download with --local-dir to get a plain directory and import that")

		return report, nil
	case len(walked.symlinks) > 0:
		report.add(SeverityError, ProblemSymlink, walked.symlinks[0],
			"%d symlink(s) found, e.g. %s; copy the files themselves", len(walked.symlinks), walked.symlinks[0])
	}

	if report.FileCount == 0 {
		report.add(SeverityError, ProblemEmpty, "", "directory holds no files")

		return report, nil
	}

	if len(walked.tempFiles) > 0 {
		report.add(SeverityWarning, ProblemTempFiles, walked.tempFiles[0],
			"%d partial or temporary file(s) found, e.g. %s; they will be published too; "+
				"make sure the copy has finished", len(walked.tempFiles), walked.tempFiles[0])
	}

	if hasTopLevel(walked, ModelYAMLFileName) {
		if err := checkModelYAML(filepath.Join(dir, ModelYAMLFileName)); err != nil {
			report.add(SeverityError, ProblemModelYAMLInvalid, "", "model.yaml cannot be parsed: %v", err)
		}
	}

	if hasTopLevel(walked, configFileName) {
		if err := checkJSONObject(filepath.Join(dir, configFileName)); err != nil {
			if errors.Is(err, fs.ErrPermission) {
				return nil, err
			}

			report.add(SeverityError, ProblemConfigInvalid, "", "config.json cannot be parsed: %v", err)
		}
	}

	hasIndex := hasTopLevel(walked, safetensorsIndexName)
	hasSafetensors := len(walked.safetensors) > 0 || hasIndex

	// Format is only what the directory is shown as; every format present is
	// checked, so a stray .gguf cannot hide broken safetensors shards.
	switch {
	case len(walked.ggufs) > 0:
		report.Format = FormatGGUF
	case len(walked.stratas) > 0:
		report.Format = FormatStrata
	case hasSafetensors:
		report.Format = FormatSafetensors
	case len(walked.bins) > 0:
		report.Format = FormatBin
	default:
		report.add(SeverityWarning, ProblemNoKnownWeights, "",
			"no .safetensors, .gguf, .strata or pytorch_model*.bin weights found")
	}

	if len(walked.ggufs) > 0 {
		checkGGUF(walked.ggufs, report)
	}

	if hasSafetensors || len(walked.bins) > 0 {
		checkHFCommon(walked, report)
	}

	if hasSafetensors {
		if err := checkSafetensorsDir(ctx, dir, walked, opts.Deep, report); err != nil {
			return nil, err
		}
	}

	return report, nil
}

func hasTopLevel(walked *walkResult, name string) bool {
	_, ok := walked.topLevelFiles[name]

	return ok
}

func walkModelDir(ctx context.Context, dir string, report *DirReport) (*walkResult, error) {
	walked := &walkResult{topLevelFiles: map[string]struct{}{}}

	err := filepath.WalkDir(dir, func(path string, d fs.DirEntry, walkErr error) error {
		if walkErr != nil {
			return walkErr
		}

		if err := ctx.Err(); err != nil {
			return err
		}

		rel, err := filepath.Rel(dir, path)
		if err != nil {
			return err
		}

		if rel == "." {
			return nil
		}

		if rel == hfCacheDirName && d.IsDir() {
			return filepath.SkipDir
		}

		underSnapshots := strings.HasPrefix(rel, snapshotsDirName+string(filepath.Separator))

		if rel == snapshotsDirName && d.IsDir() {
			walked.hasSnapshots = true
		}

		// WalkDir reports entries via Lstat, so a symlink is never followed.
		if d.Type()&fs.ModeSymlink != 0 {
			walked.symlinks = append(walked.symlinks, rel)
			if underSnapshots {
				walked.snapshotLinks++
			}

			return nil
		}

		if d.IsDir() {
			return nil
		}

		info, err := d.Info()
		if err != nil {
			return err
		}

		if underSnapshots {
			walked.snapshotFiles++
		}

		report.FileCount++
		report.SizeBytes += info.Size()

		name := d.Name()
		if strings.HasSuffix(name, ".part") || rsyncTempName.MatchString(name) {
			walked.tempFiles = append(walked.tempFiles, rel)
		}

		if !strings.ContainsRune(rel, filepath.Separator) {
			walked.topLevelFiles[name] = struct{}{}
		}

		switch {
		case strings.HasSuffix(name, ".safetensors"):
			walked.safetensors = append(walked.safetensors, walkedFile{rel: rel, size: info.Size()})
		case strings.HasSuffix(name, ".gguf"):
			walked.ggufs = append(walked.ggufs, rel)
		case strings.HasSuffix(name, ".strata"):
			walked.stratas = append(walked.stratas, rel)
		case pytorchBinName.MatchString(name):
			walked.bins = append(walked.bins, rel)
		}

		return nil
	})
	if err != nil {
		return nil, err
	}

	return walked, nil
}

func checkModelYAML(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}

	var y ModelYAML

	return yaml.Unmarshal(data, &y)
}

func checkSafetensorsDir(ctx context.Context, dir string, walked *walkResult, deep bool, report *DirReport) error {
	if hasTopLevel(walked, safetensorsIndexName) {
		if err := checkSafetensorsIndex(dir, walked, report); err != nil {
			return err
		}
	}

	if !deep {
		return nil
	}

	for _, shard := range walked.safetensors {
		if err := ctx.Err(); err != nil {
			return err
		}

		code, msg, err := checkSafetensorsSize(filepath.Join(dir, shard.rel), shard.size)
		if err != nil {
			return err
		}

		if code != "" {
			report.add(SeverityError, code, shard.rel, "%s: %s", shard.rel, msg)
		}
	}

	return nil
}

// checkHFCommon covers what a Hugging Face layout should carry besides weights.
func checkHFCommon(walked *walkResult, report *DirReport) {
	if !hasTopLevel(walked, configFileName) {
		report.add(SeverityWarning, ProblemConfigMissing, "", "config.json is missing")
	}

	if !hasAnyTopLevel(walked, tokenizerFiles) {
		report.add(SeverityWarning, ProblemTokenizerMissing, "",
			"no tokenizer file (%s) found", strings.Join(tokenizerFiles, ", "))
	}
}

func hasAnyTopLevel(walked *walkResult, names []string) bool {
	for _, name := range names {
		if hasTopLevel(walked, name) {
			return true
		}
	}

	return false
}

func checkJSONObject(path string) error {
	data, err := os.ReadFile(path)
	if err != nil {
		return err
	}

	var obj map[string]any

	return json.Unmarshal(data, &obj)
}

func checkSafetensorsIndex(dir string, walked *walkResult, report *DirReport) error {
	data, err := os.ReadFile(filepath.Join(dir, safetensorsIndexName))
	if err != nil {
		return err
	}

	var index struct {
		WeightMap map[string]string `json:"weight_map"`
	}

	if err := json.Unmarshal(data, &index); err != nil || len(index.WeightMap) == 0 {
		msg := "weight_map is empty"
		if err != nil {
			msg = err.Error()
		}

		report.add(SeverityError, ProblemIndexInvalid, "", "%s cannot be used: %s", safetensorsIndexName, msg)

		return nil
	}

	shards := map[string]struct{}{}
	for _, file := range index.WeightMap {
		shards[file] = struct{}{}
	}

	var missing []string

	for file := range shards {
		if _, ok := walked.topLevelFiles[file]; !ok {
			missing = append(missing, file)
		}
	}

	if len(missing) > 0 {
		sort.Strings(missing)
		report.add(SeverityError, ProblemShardMissing, missing[0],
			"%d shard(s) named in %s are missing: %s", len(missing), safetensorsIndexName, strings.Join(missing, ", "))
	}

	return nil
}

// checkSafetensorsSize compares a shard's size, as the walk saw it, with 8 +
// header length + the largest data offset its header declares, which is how a
// truncated copy shows.
func checkSafetensorsSize(path string, size int64) (code, msg string, err error) {
	f, err := os.Open(path)
	if err != nil {
		return "", "", err
	}
	defer f.Close()

	header, err := modelmeta.ReadSafetensorsHeader(f, size)
	if err != nil {
		var formatErr *modelmeta.SafetensorsFormatError
		if !errors.As(err, &formatErr) {
			return "", "", err
		}

		if formatErr.Truncated {
			return ProblemShardTruncated, formatErr.Reason, nil
		}

		return ProblemShardInvalid, formatErr.Reason, nil
	}

	var dataEnd uint64

	for name, tensor := range header.Tensors {
		if len(tensor.DataOffsets) != 2 {
			return ProblemShardInvalid, fmt.Sprintf("tensor %q has no usable data_offsets", name), nil
		}

		dataEnd = max(dataEnd, tensor.DataOffsets[1])
	}

	if want := int64(8 + header.Len + dataEnd); size != want {
		return ProblemShardTruncated, fmt.Sprintf("size is %d bytes, header declares %d", size, want), nil
	}

	return "", "", nil
}

func checkGGUF(files []string, report *DirReport) {
	type split struct {
		total int
		have  map[int]bool
	}

	splits := map[string]*split{}

	for _, rel := range files {
		m := ggufSplitName.FindStringSubmatch(filepath.Base(rel))
		if m == nil {
			continue
		}

		part, _ := strconv.Atoi(m[2])
		total, _ := strconv.Atoi(m[3])
		key := filepath.Join(filepath.Dir(rel), m[1]) + "-*-of-" + m[3] + ".gguf"

		s, ok := splits[key]
		if !ok {
			s = &split{total: total, have: map[int]bool{}}
			splits[key] = s
		}

		s.have[part] = true
	}

	keys := make([]string, 0, len(splits))
	for key := range splits {
		keys = append(keys, key)
	}

	sort.Strings(keys)

	for _, key := range keys {
		s := splits[key]

		var missing []string

		for i := 1; i <= s.total; i++ {
			if !s.have[i] {
				missing = append(missing, fmt.Sprintf("%05d", i))
			}
		}

		if len(missing) > 0 {
			report.add(SeverityError, ProblemGGUFSplitMissing, key,
				"split GGUF %s is missing part(s) %s", key, strings.Join(missing, ", "))
		}
	}
}
