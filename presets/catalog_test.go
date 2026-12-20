package presets_test

import (
	"errors"
	"io/fs"
	"os"
	"testing"
	"testing/fstest"

	"github.com/containeroo/notifykit/presets"
	"github.com/stretchr/testify/assert"
	"github.com/stretchr/testify/require"
)

// settings models a caller-defined preset configuration.
type settings struct {
	// Name labels the integration.
	Name string `yaml:"name"`
}

// example supplies a complete bundled webhook.
func example() fstest.MapFS {
	return fstest.MapFS{
		"webhook/b/preset.yaml": {Data: []byte("name: Original")},
		"webhook/b/body.tmpl":   {Data: []byte("body")},
		"webhook/b/title.tmpl":  {Data: []byte("title")},
	}
}

func TestLoad(t *testing.T) {
	t.Parallel()
	t.Run("sorts and replaces whole presets", func(t *testing.T) {
		t.Parallel()
		dir := t.TempDir()
		root := dir + "/webhook/b"
		require.NoError(t, os.MkdirAll(root, 0700))
		require.NoError(t, os.WriteFile(root+"/preset.yaml", []byte("name: New"), 0600))
		require.NoError(t, os.WriteFile(root+"/body.tmpl", []byte("replacement"), 0600))
		files := example()
		files["webhook/a/preset.yaml"] = &fstest.MapFile{Data: []byte("name: First")}
		files["webhook/a/body.tmpl"] = &fstest.MapFile{Data: []byte("first")}
		sources, err := presets.Sources(files, dir)
		require.NoError(t, err)
		got, err := presets.Load[settings](sources, "webhook", nil)
		require.NoError(t, err)
		require.Len(t, got, 2)
		assert.Equal(t, "a", got[0].ID)
		assert.Equal(t, presets.Bundle[settings]{ID: "b", Metadata: settings{Name: "New"}, Body: "replacement"}, got[1])
	})
	t.Run("validates even shadowed entries", func(t *testing.T) {
		t.Parallel()
		invalid := errors.New("unsupported name")
		_, err := presets.Load([]fs.FS{example(), example()}, "webhook", func(b presets.Bundle[settings]) error {
			assert.Equal(t, "title", b.Title)
			return invalid
		})
		require.ErrorIs(t, err, invalid)
		assert.ErrorContains(t, err, "webhook/b")
	})
	t.Run("rejects unknown settings", func(t *testing.T) {
		t.Parallel()
		files := example()
		files["webhook/b/preset.yaml"].Data = []byte("typo: wrong")
		_, err := presets.Load[settings]([]fs.FS{files}, "webhook", nil)
		require.ErrorContains(t, err, "typo")
	})
	t.Run("rejects duplicate keys", func(t *testing.T) {
		t.Parallel()
		files := example()
		files["webhook/b/preset.yaml"].Data = []byte("name: A\nname: B")
		_, err := presets.Load[settings]([]fs.FS{files}, "webhook", nil)
		require.Error(t, err)
	})
	t.Run("rejects blank bodies", func(t *testing.T) {
		t.Parallel()
		files := example()
		files["webhook/b/body.tmpl"].Data = []byte(" ")
		_, err := presets.Load[settings]([]fs.FS{files}, "webhook", nil)
		require.ErrorContains(t, err, "body template")
	})
	t.Run("ignores missing kinds", func(t *testing.T) {
		t.Parallel()
		entries, err := presets.Load[settings]([]fs.FS{example()}, "email", nil)
		require.NoError(t, err)
		assert.Empty(t, entries)
	})
}
