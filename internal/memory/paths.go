package memory

import (
	"errors"
	"os"
	"path/filepath"
	"runtime"
	"strings"

	"github.com/MalfuRisa/RCAgent-Go/internal/archive"
)

func nativePath(path string) string {
	path = strings.ReplaceAll(path, "\\", "/")
	if runtime.GOOS == "windows" && len(path) >= 7 && strings.HasPrefix(path, "/mnt/") && path[6] == '/' {
		return strings.ToUpper(path[5:6]) + ":" + path[6:]
	}
	if runtime.GOOS != "windows" && len(path) >= 3 && path[1:3] == ":/" {
		return "/mnt/" + strings.ToLower(path[:1]) + path[2:]
	}
	return filepath.FromSlash(path)
}

// ResolveArchive preserves valid pointers and rebases old sibling checkout paths.
func ResolveArchive(location, reference string) (string, error) {
	path := nativePath(location)
	if !filepath.IsAbs(path) {
		return "", errors.New("archive location must be absolute")
	}
	root, err := filepath.EvalSymlinks(path)
	if err == nil || !os.IsNotExist(err) || reference == "" {
		return root, err
	}
	reference = nativePath(reference)
	for _, previous := range []string{"RCAgent", "RCAgent-multiturn"} {
		old := filepath.Join(filepath.Dir(reference), previous, "var")
		relative, relErr := filepath.Rel(old, path)
		if relErr != nil || !filepath.IsLocal(relative) {
			continue
		}
		current, err := filepath.EvalSymlinks(filepath.Join(reference, "var"))
		if err != nil {
			return "", err
		}
		root, err := filepath.EvalSymlinks(filepath.Join(current, relative))
		if err != nil {
			return "", err
		}
		relative, err = filepath.Rel(current, root)
		if err != nil || !filepath.IsLocal(relative) {
			return "", errors.New("archive is outside the relocated var directory")
		}
		return root, nil
	}
	return "", err
}

func Original(location, reference, id string) (string, error) {
	if !archive.ValidSourceID(id) {
		return "", errors.New("invalid original source ID")
	}
	root, err := ResolveArchive(location, reference)
	if err != nil {
		return "", err
	}
	sources := filepath.Join(root, "sources")
	path, err := filepath.EvalSymlinks(filepath.Join(sources, id+".json"))
	if err == nil && filepath.Dir(path) != sources {
		return "", errors.New("original source is outside its run archive")
	}
	return path, err
}
