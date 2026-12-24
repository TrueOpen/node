package node

import (
	"os"
	"path/filepath"
	"regexp"
	"strings"
	"testing"

	"github.com/stretchr/testify/require"
)

var (
	workflowUsesLinePattern  = regexp.MustCompile(`^\s*(?:-\s*)?uses:\s*(.+?)\s*$`)
	pinnedActionRefPattern   = regexp.MustCompile(`^[A-Za-z0-9_.-]+/[A-Za-z0-9_.-]+(?:/[A-Za-z0-9_./-]+)?@[0-9a-f]{40}$`)
)

func TestGitHubWorkflowActionsPinnedToCommitSHAs(t *testing.T) {
	paths, err := filepath.Glob(filepath.Join(".github", "workflows", "*.yml"))
	require.NoError(t, err)
	yamlPaths, err := filepath.Glob(filepath.Join(".github", "workflows", "*.yaml"))
	require.NoError(t, err)
	paths = append(paths, yamlPaths...)
	require.NotEmpty(t, paths, "expected at least one GitHub Actions workflow file")

	checkedUses := 0
	for _, p := range paths {
		raw, err := os.ReadFile(p)
		require.NoError(t, err)
		lines := strings.Split(string(raw), "\n")
		for idx, line := range lines {
			trimmed := strings.TrimSpace(line)
			if trimmed == "" || strings.HasPrefix(trimmed, "#") {
				continue
			}
			m := workflowUsesLinePattern.FindStringSubmatch(line)
			if m == nil {
				continue
			}
			ref := m[1]
			if commentIdx := strings.Index(ref, "#"); commentIdx >= 0 {
				ref = strings.TrimSpace(ref[:commentIdx])
			}
			ref = strings.Trim(ref, `"'`)
			if strings.HasPrefix(ref, "./") {
				continue
			}
			checkedUses++
			require.Regexpf(
				t,
				pinnedActionRefPattern,
				ref,
				"%s:%d action reference %q must be pinned to a full 40-character lowercase hex commit SHA",
				p,
				idx+1,
				ref,
			)
		}
	}
	require.Positive(t, checkedUses, "expected at least one third-party uses: reference across workflows")
}
