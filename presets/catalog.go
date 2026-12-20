// Package presets loads application-defined notification presets from embedded and local files.
package presets

import (
	"errors"
	"fmt"
	"io/fs"
	"maps"
	"os"
	"slices"
	"strings"

	"go.yaml.in/yaml/v4"
)

// Sources returns the bundled filesystem followed by trusted override directories in order.
func Sources(bundled fs.FS, dirs ...string) ([]fs.FS, error) {
	sources := []fs.FS{bundled}
	for _, dir := range dirs {
		info, err := os.Stat(dir)
		if err != nil {
			return nil, err
		}

		if !info.IsDir() {
			return nil, fmt.Errorf("template directory %q is not a directory", dir)
		}
		sources = append(sources, os.DirFS(dir))
	}
	return sources, nil
}

// Bundle contains strict preset.yaml metadata and the template files for one preset.
type Bundle[T any] struct {
	// ID is the preset directory name within its delivery kind.
	ID string
	// Metadata holds the application's decoded preset settings.
	Metadata T
	// Body contains the required body.tmpl source.
	Body string
	// Title contains title.tmpl when present.
	Title string
}

// Load validates every preset before overlaying complete directories by ID.
// Later sources win. Results are sorted by ID. A missing kind contributes no entries.
// The optional validate callback may enforce application-specific requirements.
func Load[T any](sources []fs.FS, kind string, validate func(Bundle[T]) error) ([]Bundle[T], error) {
	if !fs.ValidPath(kind) || kind == "." || strings.Contains(kind, "/") {
		return nil, fmt.Errorf("invalid preset kind %q", kind)
	}
	byID := make(map[string]Bundle[T])
	for _, source := range sources {
		if err := overlay(source, kind, byID, validate); err != nil {
			return nil, err
		}
	}

	result := make([]Bundle[T], 0, len(byID))
	for _, id := range slices.Sorted(maps.Keys(byID)) {
		result = append(result, byID[id])
	}
	return result, nil
}

// overlay replaces complete presets without inheriting files from earlier sources.
func overlay[T any](source fs.FS, kind string, byID map[string]Bundle[T], validate func(Bundle[T]) error) error {
	entries, err := fs.ReadDir(source, kind)
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}

	for _, entry := range entries {
		if !entry.IsDir() {
			continue
		}
		root := kind + "/" + entry.Name()
		bundle := Bundle[T]{ID: entry.Name()}
		if err := bundle.read(source, root); err != nil {
			return fmt.Errorf("preset %s: %w", root, err)
		}

		if validate != nil {
			if err := validate(bundle); err != nil {
				return fmt.Errorf("preset %s: %w", root, err)
			}
		}
		byID[bundle.ID] = bundle
	}
	return nil
}

// read decodes one directory, allowing body-only integrations to omit the title.
func (b *Bundle[T]) read(source fs.FS, root string) error {
	data, err := fs.ReadFile(source, root+"/preset.yaml")
	if err != nil {
		return err
	}

	if err := yaml.Load(data, &b.Metadata, yaml.WithKnownFields(), yaml.WithUniqueKeys()); err != nil {
		return fmt.Errorf("preset.yaml: %w", err)
	}

	body, err := fs.ReadFile(source, root+"/body.tmpl")
	if err != nil {
		return err
	}

	if strings.TrimSpace(string(body)) == "" {
		return errors.New("body template must not be empty")
	}
	b.Body = string(body)

	title, err := fs.ReadFile(source, root+"/title.tmpl")
	if errors.Is(err, fs.ErrNotExist) {
		return nil
	}
	if err != nil {
		return err
	}

	if strings.TrimSpace(string(title)) == "" {
		return errors.New("title template must not be empty")
	}
	b.Title = string(title)
	return nil
}
