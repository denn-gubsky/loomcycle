package fluid

import "encoding/json"

// A gallery (RFC IR §4.3) shows its images as tiles of one shape, in a grid
// or a row, and the person enlarges one over the page and steps through the
// rest. Its children are ordinary image nodes, so their sources are pinned,
// checked and hidden as any image's are. Enlarging is the page's own: it
// changes no tree and sends no event.

// TypeGallery is the gallery's node type.
const TypeGallery = "gallery"

const (
	// MaxGalleryImages bounds a gallery's images.
	MaxGalleryImages = 60
	// maxGalleryColumns bounds a grid's columns, as a grid node draws them.
	maxGalleryColumns = 6
)

var galleryLayouts = []string{"grid", "row"}

func checkGallery(n *Node) error {
	if len(n.Children) > MaxGalleryImages {
		return invalidf("node %q: a gallery has at most %d images, not %d", n.ID, MaxGalleryImages, len(n.Children))
	}
	for _, c := range n.Children {
		if c.Type != "image" {
			return invalidf("node %q: a gallery holds only images, not %q (%s)", n.ID, c.ID, c.Type)
		}
	}
	if err := optionalText(n, "label"); err != nil {
		return err
	}
	if err := enumProp(n, "layout", galleryLayouts...); err != nil {
		return err
	}
	if err := enumProp(n, "aspect", imageAspects...); err != nil {
		return err
	}
	if raw, ok := n.Props["columns"]; ok && !isNull(raw) {
		var c int
		if json.Unmarshal(raw, &c) != nil || c < 1 || c > maxGalleryColumns {
			return invalidf("node %q: a gallery's columns is a whole number, 1 to %d", n.ID, maxGalleryColumns)
		}
	}
	return nil
}
