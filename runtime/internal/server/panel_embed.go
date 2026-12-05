package server

import (
	"embed"
	"errors"
	"os"
	"path/filepath"
)

//go:embed panel_dist/*
var embeddedPanelFS embed.FS

// loadPanelHTML locates the single-file Web panel `index.html`.
// Precedence: explicitHTML -> explicit publicDir -> go:embed panel_dist/index.html -> monorepo fallback.
// When publicDir is explicitly provided and lacks index.html, returns (nil, false, nil) without fallback.
func loadPanelHTML(publicDir string, explicitHTML []byte) ([]byte, bool, error) {
	if len(explicitHTML) > 0 {
		return explicitHTML, true, nil
	}
	if publicDir != "" {
		data, err := os.ReadFile(filepath.Join(publicDir, "index.html"))
		if err == nil {
			return data, true, nil
		}
		if errors.Is(err, os.ErrNotExist) {
			return nil, false, nil
		}
		return nil, false, err
	}

	if data, err := embeddedPanelFS.ReadFile("panel_dist/index.html"); err == nil && len(data) > 0 {
		return data, true, nil
	}

	// Monorepo development fallback: check sibling packages/panel/dist/index.html from CWD or binary path.
	var searchRoots []string
	if wd, err := os.Getwd(); err == nil && wd != "" {
		searchRoots = append(searchRoots, wd)
	}
	if exe, err := os.Executable(); err == nil && exe != "" {
		searchRoots = append(searchRoots, filepath.Dir(exe))
	}
	relCandidates := []string{
		filepath.Join("packages", "panel", "dist", "index.html"),
		filepath.Join("..", "packages", "panel", "dist", "index.html"),
		filepath.Join("..", "..", "packages", "panel", "dist", "index.html"),
		filepath.Join("..", "..", "..", "packages", "panel", "dist", "index.html"),
		filepath.Join("..", "..", "..", "..", "packages", "panel", "dist", "index.html"),
	}
	for _, root := range searchRoots {
		for _, rel := range relCandidates {
			cand := filepath.Join(root, rel)
			if data, err := os.ReadFile(cand); err == nil && len(data) > 0 {
				return data, true, nil
			}
		}
	}

	return nil, false, nil
}
