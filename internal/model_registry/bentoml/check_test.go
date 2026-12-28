package bentoml

import (
	"context"
	"os"
	"path/filepath"
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func problemCodes(r *DirReport, severity Severity) []string {
	var codes []string

	for _, p := range r.Problems {
		if p.Severity == severity {
			codes = append(codes, p.Code)
		}
	}

	return codes
}

func TestCheckModelDir(t *testing.T) {
	cases := []struct {
		name      string
		build     func(t *testing.T, dir string)
		format    ModelFormat
		errors    []string
		warnings  []string
		shallowOK bool // the error is only found by a deep check
	}{
		{
			name:   "complete sharded HF directory",
			build:  func(t *testing.T, dir string) { writeHFSharded(t, dir, 3) },
			format: FormatSafetensors,
		},
		{
			name:   "single-file safetensors",
			build:  writeHFSingle,
			format: FormatSafetensors,
		},
		{
			name: "missing shard",
			build: func(t *testing.T, dir string) {
				writeHFSharded(t, dir, 3)
				require.NoError(t, os.Remove(filepath.Join(dir, "model-00002-of-00003.safetensors")))
			},
			format: FormatSafetensors,
			errors: []string{ProblemShardMissing},
		},
		{
			name: "index whose shards are all missing",
			build: func(t *testing.T, dir string) {
				writeHFSharded(t, dir, 2)
				require.NoError(t, os.Remove(filepath.Join(dir, "model-00001-of-00002.safetensors")))
				require.NoError(t, os.Remove(filepath.Join(dir, "model-00002-of-00002.safetensors")))
			},
			format: FormatSafetensors,
			errors: []string{ProblemShardMissing},
		},
		{
			name: "a GGUF file does not hide a truncated safetensors shard",
			build: func(t *testing.T, dir string) {
				writeHFSharded(t, dir, 2)
				writeFile(t, filepath.Join(dir, "extra-q4.gguf"), []byte("GGUF"))
				shard := filepath.Join(dir, "model-00002-of-00002.safetensors")
				info, err := os.Stat(shard)
				require.NoError(t, err)
				require.NoError(t, os.Truncate(shard, info.Size()-10))
			},
			format:    FormatGGUF,
			errors:    []string{ProblemShardTruncated},
			shallowOK: true,
		},
		{
			name: "a GGUF file does not hide a missing safetensors shard",
			build: func(t *testing.T, dir string) {
				writeHFSharded(t, dir, 2)
				writeFile(t, filepath.Join(dir, "extra-q4.gguf"), []byte("GGUF"))
				require.NoError(t, os.Remove(filepath.Join(dir, "model-00001-of-00002.safetensors")))
			},
			format: FormatGGUF,
			errors: []string{ProblemShardMissing},
		},
		{
			name: "unparseable index",
			build: func(t *testing.T, dir string) {
				writeHFSharded(t, dir, 2)
				writeFile(t, filepath.Join(dir, safetensorsIndexName), []byte("{"))
			},
			format: FormatSafetensors,
			errors: []string{ProblemIndexInvalid},
		},
		{
			name: "truncated shard",
			build: func(t *testing.T, dir string) {
				writeHFSharded(t, dir, 2)
				shard := filepath.Join(dir, "model-00002-of-00002.safetensors")
				info, err := os.Stat(shard)
				require.NoError(t, err)
				require.NoError(t, os.Truncate(shard, info.Size()-10))
			},
			format:    FormatSafetensors,
			errors:    []string{ProblemShardTruncated},
			shallowOK: true,
		},
		{
			name: "shard cut inside its header",
			build: func(t *testing.T, dir string) {
				writeHFSingle(t, dir)
				require.NoError(t, os.Truncate(filepath.Join(dir, singleSafetensors), 20))
			},
			format:    FormatSafetensors,
			errors:    []string{ProblemShardTruncated},
			shallowOK: true,
		},
		{
			name: "shard header is not JSON",
			build: func(t *testing.T, dir string) {
				writeHFSingle(t, dir)
				writeFile(t, filepath.Join(dir, singleSafetensors), append([]byte{4, 0, 0, 0, 0, 0, 0, 0}, []byte("nope")...))
			},
			format:    FormatSafetensors,
			errors:    []string{ProblemShardInvalid},
			shallowOK: true,
		},
		{
			name: "broken config.json",
			build: func(t *testing.T, dir string) {
				writeHFSingle(t, dir)
				writeFile(t, filepath.Join(dir, configFileName), []byte(`{"model_type":`))
			},
			format: FormatSafetensors,
			errors: []string{ProblemConfigInvalid},
		},
		{
			name: "no config.json is a warning",
			build: func(t *testing.T, dir string) {
				writeHFSingle(t, dir)
				require.NoError(t, os.Remove(filepath.Join(dir, configFileName)))
			},
			format:   FormatSafetensors,
			warnings: []string{ProblemConfigMissing},
		},
		{
			name: "safetensors without index or model.safetensors is accepted",
			build: func(t *testing.T, dir string) {
				writeFile(t, filepath.Join(dir, "adapter_model.safetensors"), safetensorsBytes(t, 8))
				writeFile(t, filepath.Join(dir, configFileName), []byte(`{}`))
				writeFile(t, filepath.Join(dir, "tokenizer.json"), []byte(`{}`))
			},
			format: FormatSafetensors,
		},
		{
			name: "missing tokenizer is only a warning",
			build: func(t *testing.T, dir string) {
				writeHFSingle(t, dir)
				require.NoError(t, os.Remove(filepath.Join(dir, "tokenizer_config.json")))
			},
			format:   FormatSafetensors,
			warnings: []string{ProblemTokenizerMissing},
		},
		{
			name: ".bin-only HF model",
			build: func(t *testing.T, dir string) {
				writeFile(t, filepath.Join(dir, "pytorch_model.bin"), []byte("pickle"))
				writeFile(t, filepath.Join(dir, configFileName), []byte(`{}`))
				writeFile(t, filepath.Join(dir, "tokenizer.json"), []byte(`{}`))
			},
			format: FormatBin,
		},
		{
			name: "sharded .bin without config",
			build: func(t *testing.T, dir string) {
				writeFile(t, filepath.Join(dir, "pytorch_model-00001-of-00002.bin"), []byte("x"))
				writeFile(t, filepath.Join(dir, "pytorch_model-00002-of-00002.bin"), []byte("x"))
			},
			format:   FormatBin,
			warnings: []string{ProblemConfigMissing, ProblemTokenizerMissing},
		},
		{
			name: "GGUF",
			build: func(t *testing.T, dir string) {
				writeFile(t, filepath.Join(dir, "qwen3-q4_k_m.gguf"), []byte("GGUF...."))
			},
			format: FormatGGUF,
		},
		{
			name: "complete split GGUF",
			build: func(t *testing.T, dir string) {
				for _, part := range []string{"00001", "00002"} {
					writeFile(t, filepath.Join(dir, "m-q8-"+part+"-of-00002.gguf"), []byte("GGUF"))
				}
			},
			format: FormatGGUF,
		},
		{
			name: "split GGUF missing a part",
			build: func(t *testing.T, dir string) {
				for _, part := range []string{"00001", "00003"} {
					writeFile(t, filepath.Join(dir, "m-q8-"+part+"-of-00003.gguf"), []byte("GGUF"))
				}
			},
			format: FormatGGUF,
			errors: []string{ProblemGGUFSplitMissing},
		},
		{
			name:   "empty directory",
			build:  func(t *testing.T, dir string) {},
			format: FormatUnknown,
			errors: []string{ProblemEmpty},
		},
		{
			name: "nothing but a .cache directory counts as empty",
			build: func(t *testing.T, dir string) {
				writeFile(t, filepath.Join(dir, ".cache", "huggingface", "download", "x.incomplete"), []byte("x"))
			},
			format: FormatUnknown,
			errors: []string{ProblemEmpty},
		},
		{
			name: "a .strata file is complete without config and tokenizer",
			build: func(t *testing.T, dir string) {
				writeFile(t, filepath.Join(dir, "m-SQ-10.strata"), []byte("STRATA"))
			},
			format: FormatStrata,
		},
		{
			name: "no known weights is a warning",
			build: func(t *testing.T, dir string) {
				writeFile(t, filepath.Join(dir, "README.md"), []byte("hi"))
				writeFile(t, filepath.Join(dir, configFileName), []byte(`{}`))
			},
			format:   FormatUnknown,
			warnings: []string{ProblemNoKnownWeights},
		},
		{
			name: "symlink",
			build: func(t *testing.T, dir string) {
				writeHFSingle(t, dir)
				require.NoError(t, os.Symlink(filepath.Join(dir, configFileName), filepath.Join(dir, "generation_config.json")))
			},
			format: FormatSafetensors,
			errors: []string{ProblemSymlink},
		},
		{
			name: "HF cache layout",
			build: func(t *testing.T, dir string) {
				blobs := filepath.Join(dir, "blobs")
				snap := filepath.Join(dir, "snapshots", "abc123")
				writeFile(t, filepath.Join(blobs, "b1"), []byte(`{}`))
				writeFile(t, filepath.Join(blobs, "b2"), safetensorsBytes(t, 8))
				writeFile(t, filepath.Join(dir, "refs", "main"), []byte("abc123"))
				require.NoError(t, os.MkdirAll(snap, 0o755))
				require.NoError(t, os.Symlink("../../blobs/b1", filepath.Join(snap, configFileName)))
				require.NoError(t, os.Symlink("../../blobs/b2", filepath.Join(snap, singleSafetensors)))
			},
			format: FormatUnknown,
			errors: []string{ProblemHFCacheLayout},
		},
		{
			name: "partial download file is a warning",
			build: func(t *testing.T, dir string) {
				writeHFSingle(t, dir)
				writeFile(t, filepath.Join(dir, "model-00002.safetensors.part"), []byte("x"))
			},
			format:   FormatSafetensors,
			warnings: []string{ProblemTempFiles},
		},
		{
			name: "rsync temp file is a warning",
			build: func(t *testing.T, dir string) {
				writeHFSingle(t, dir)
				writeFile(t, filepath.Join(dir, ".model.safetensors.Ab12Cd"), []byte("x"))
			},
			format:   FormatSafetensors,
			warnings: []string{ProblemTempFiles},
		},
		{
			name: "unparseable model.yaml",
			build: func(t *testing.T, dir string) {
				writeHFSingle(t, dir)
				writeFile(t, filepath.Join(dir, ModelYAMLFileName), []byte("name: [unclosed"))
			},
			format: FormatSafetensors,
			errors: []string{ProblemModelYAMLInvalid},
		},
	}

	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			dir := t.TempDir()
			tc.build(t, dir)

			report, err := CheckModelDir(context.Background(), dir, deep())
			require.NoError(t, err)

			assert.Equal(t, tc.format, report.Format)
			assert.ElementsMatch(t, tc.errors, problemCodes(report, SeverityError), "%+v", report.Problems)
			assert.ElementsMatch(t, tc.warnings, problemCodes(report, SeverityWarning), "%+v", report.Problems)
			assert.Equal(t, len(tc.errors) == 0, report.Ready())

			if tc.shallowOK {
				report, err := CheckModelDir(context.Background(), dir, CheckOptions{})
				require.NoError(t, err)
				assert.True(t, report.Ready(), "%+v", report.Problems)
			}
		})
	}
}

func TestCheckModelDirSkipsCache(t *testing.T) {
	dir := t.TempDir()
	writeHFSingle(t, dir)
	writeFile(t, filepath.Join(dir, ".cache", "huggingface", "download", "model.safetensors.part"), []byte("x"))
	require.NoError(t, os.Symlink("/nonexistent", filepath.Join(dir, ".cache", "link")))

	report, err := CheckModelDir(context.Background(), dir, deep())
	require.NoError(t, err)
	assert.Empty(t, report.Problems)
	assert.Equal(t, 3, report.FileCount)
}

// Problems about one fixed file name it in the message, so they carry no path.
func TestCheckModelDirFixedFileProblemsHaveNoPath(t *testing.T) {
	dir := t.TempDir()
	writeHFSingle(t, dir)
	require.NoError(t, os.Remove(filepath.Join(dir, configFileName)))
	writeFile(t, filepath.Join(dir, ModelYAMLFileName), []byte("name: [unclosed"))

	report, err := CheckModelDir(context.Background(), dir, deep())
	require.NoError(t, err)

	codes := map[string]bool{}

	for _, p := range report.Problems {
		codes[p.Code] = true

		if p.Code == ProblemConfigMissing || p.Code == ProblemModelYAMLInvalid {
			assert.Empty(t, p.Path, p.Code)
		}
	}

	assert.True(t, codes[ProblemConfigMissing] && codes[ProblemModelYAMLInvalid], "%+v", report.Problems)
}
