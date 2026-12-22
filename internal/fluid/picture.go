package fluid

import (
	"encoding/json"
	"path"
	"strings"
)

// MaxPicture bounds a picture of the workspace a surface shows.
const MaxPicture = 8 << 20

// PictureTypes are the pictures a surface's page may show, by extension.
var PictureTypes = map[string]string{
	".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg",
	".gif": "image/gif", ".webp": "image/webp", ".svg": "image/svg+xml",
	".avif": "image/avif",
}

// PicturePath reports whether rel names a picture a surface may show: a
// relative path, already clean, with a picture's extension and no dot-file
// or empty segment. The page's ./_fluid/files/ route and a snapshot's
// bundle (RFC IE §4.2) read a workspace's pictures by this one rule.
func PicturePath(rel string) bool { return workspaceFile(rel, PictureTypes) }

// workspaceFile is PicturePath's rule for files of the given types, by
// extension.
func workspaceFile(rel string, types map[string]string) bool {
	if _, ok := types[strings.ToLower(path.Ext(rel))]; !ok {
		return false
	}
	if strings.Contains(rel, "\\") || path.Clean("/"+rel) != "/"+rel {
		return false
	}
	for _, seg := range strings.Split(rel, "/") {
		if seg == "" || strings.HasPrefix(seg, ".") {
			return false
		}
	}
	return true
}

// PictureFiles lists the workspace files the tree's nodes show as pictures
// (a node's "file", an image's src or poster and a video's poster naming a
// file), each once, in tree order. Whether each may be shown is PicturePath's to say.
func PictureFiles(t Tree) []string {
	var out []string
	seen := map[string]bool{}
	if t.Root == nil {
		return nil
	}
	walk(t.Root, nil, func(n, _ *Node) bool {
		add := func(f string) {
			if f != "" && !seen[f] {
				seen[f] = true
				out = append(out, f)
			}
		}
		var f string
		if raw, ok := n.Props["file"]; ok && json.Unmarshal(raw, &f) == nil {
			add(f)
		}
		for _, raw := range pictureSources(n) {
			add(sourceString(raw, SourceFile))
		}
		return true
	})
	return out
}
