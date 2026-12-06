package header

import (
	"testing"

	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

func TestMerge(t *testing.T) {
	t.Parallel()
	t.Run("empty input", func(t *testing.T) {
		t.Parallel()
		assert.Nil(t, Merge(nil))
	})
	t.Run("later maps override earlier maps", func(t *testing.T) {
		t.Parallel()
		original := map[string]string{"User-Agent": "old", "x-other": "value"}
		next := map[string]string{"user-agent": "new"}
		assert.Equal(t, map[string]string{"User-Agent": "new", "X-Other": "value"}, Merge(original, next))
		assert.Equal(t, map[string]string{"User-Agent": "old", "x-other": "value"}, original)
		assert.Equal(t, map[string]string{"user-agent": "new"}, next)
	})
	t.Run("canonical spelling wins in one map", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, map[string]string{"User-Agent": "canonical"}, Merge(map[string]string{"User-Agent": "canonical", "user-agent": "lower", "USER-AGENT": "upper"}))
	})
	t.Run("lexically last spelling wins without canonical spelling", func(t *testing.T) {
		t.Parallel()
		assert.Equal(t, map[string]string{"X-Mailer": "lower"}, Merge(map[string]string{"X-MAILER": "upper", "x-mailer": "lower"}))
	})
}

func TestValidateUnique(t *testing.T) {
	t.Parallel()
	t.Run("unique names", func(t *testing.T) {
		t.Parallel()
		require.NoError(t, ValidateUnique(map[string]string{"X-Mailer": "one", "x-custom": "two"}))
	})
	t.Run("duplicate names", func(t *testing.T) {
		t.Parallel()
		require.ErrorContains(t, ValidateUnique(map[string]string{"X-Mailer": "one", "x-mailer": "two"}), "duplicate header")
	})
}
