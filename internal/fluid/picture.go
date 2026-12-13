package fluid

import (
	"path"
	"strings"
)

// MaxPicture bounds a picture of the workspace a surface shows.
const MaxPicture = 8 << 20

// PictureTypes are the pictures a surface's page may show, by extension.
var PictureTypes = map[string]string{
	".png": "image/png", ".jpg": "image/jpeg", ".jpeg": "image/jpeg",
	".gif": "image/gif", ".webp": "image/webp", ".svg": "image/svg+xml",
}

// PicturePath reports whether rel names a picture a surface may show: a
// relative path, already clean, with a picture's extension and no dot-file
// or empty segment. The page's ./_fluid/files/ route and a snapshot's
// bundle (RFC IE §4.2) read a workspace's pictures by this one rule.
func PicturePath(rel string) bool {
	if _, ok := PictureTypes[strings.ToLower(path.Ext(rel))]; !ok {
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
