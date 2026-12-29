package component

import (
	"os"
	"regexp"
	"testing"

	"github.com/stretchr/testify/require"
)

func TestLLMBenchVersion(t *testing.T) {
	project, err := os.ReadFile("../../tools/llm-bench/pyproject.toml")
	require.NoError(t, err)

	version := regexp.MustCompile(`(?m)^version = "(.+)"$`).FindSubmatch(project)
	require.NotNil(t, version)
	require.Equal(t, LLMBench, "v"+string(version[1]))

	// "latest" becomes this version when scripts/builder/build-package.sh builds the package.
	images, err := os.ReadFile("../../scripts/builder/image-lists/tool/images.txt")
	require.NoError(t, err)
	require.Equal(t, "neutree/llm-bench:latest\n", string(images))
}
