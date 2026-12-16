package filesystem

import (
	"strings"
	"testing"
	"time"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestIgnore(t *testing.T) {
	t.Run("ValidateIgnore", func(t *testing.T) {
		t.Run("accepts a typical pattern list", func(t *testing.T) {
			require.NoError(t, ValidateIgnore(""))
			require.NoError(t, ValidateIgnore("# comment\n\nlogs/\n*.log\n**/cache/**\n!important.log\nworld (copy)/\r\n"))
		})

		t.Run("rejects a list larger than the maximum length", func(t *testing.T) {
			require.NoError(t, ValidateIgnore(strings.Repeat("a", MaxIgnoreLength)))
			require.Error(t, ValidateIgnore(strings.Repeat("a", MaxIgnoreLength+1)))
		})

		t.Run("rejects a list with too many patterns", func(t *testing.T) {
			lines := make([]string, 0, MaxIgnorePatterns+1)
			for i := 0; i < MaxIgnorePatterns; i++ {
				lines = append(lines, "file")
			}
			require.NoError(t, ValidateIgnore(strings.Join(lines, "\n")))
			lines = append(lines, "file")
			require.Error(t, ValidateIgnore(strings.Join(lines, "\n")))
		})

		t.Run("does not count blank lines or comments as patterns", func(t *testing.T) {
			lines := make([]string, 0, MaxIgnorePatterns*3)
			for i := 0; i < MaxIgnorePatterns; i++ {
				lines = append(lines, "file", "", "# comment")
			}
			require.NoError(t, ValidateIgnore(strings.Join(lines, "\n")))
		})

		t.Run("rejects a pattern with too many wildcards", func(t *testing.T) {
			require.NoError(t, ValidateIgnore(strings.Repeat("*a", MaxIgnorePatternWildcards)))
			require.Error(t, ValidateIgnore(strings.Repeat("*a", MaxIgnorePatternWildcards+1)))
		})

		t.Run("does not count escaped wildcards", func(t *testing.T) {
			require.NoError(t, ValidateIgnore(strings.Repeat(`\*a`, MaxIgnorePatternWildcards+1)))
		})
	})

	t.Run("compileIgnore", func(t *testing.T) {
		t.Run("matches paths containing metacharacters literally", func(t *testing.T) {
			i, err := compileIgnore("world (copy)/\nc++/\n*.log\n!keep.log\n")
			require.NoError(t, err)
			assert.True(t, i.MatchesPath("world (copy)/level.dat"))
			assert.False(t, i.MatchesPath("world copy/level.dat"))
			assert.True(t, i.MatchesPath("c++/main.cpp"))
			assert.True(t, i.MatchesPath("logs/latest.log"))
			assert.False(t, i.MatchesPath("logs/keep.log"))
			assert.False(t, i.MatchesPath("server.jar"))
		})

		t.Run("does not expand repetition counts", func(t *testing.T) {
			i, err := compileIgnore("(a{100}){10}\n")
			require.NoError(t, err)
			assert.False(t, i.MatchesPath(strings.Repeat("a", 1000)))
			assert.True(t, i.MatchesPath("(a{100}){10}"))
		})
	})

	t.Run("ignoreMatchBudget", func(t *testing.T) {
		t.Run("allows the base budget regardless of the file count", func(t *testing.T) {
			b := &ignoreMatchBudget{base: 10 * time.Millisecond, perFile: time.Millisecond}
			require.NoError(t, b.track(9*time.Millisecond))
			require.Error(t, b.track(2*time.Millisecond))
		})

		t.Run("scales the budget with the number of files evaluated", func(t *testing.T) {
			b := &ignoreMatchBudget{base: 10 * time.Millisecond, perFile: time.Millisecond}
			for n := 0; n < 100; n++ {
				require.NoError(t, b.track(900*time.Microsecond))
			}
			require.Error(t, b.track(20*time.Millisecond))
		})
	})
}
