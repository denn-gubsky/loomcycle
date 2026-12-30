package config

import (
	"bytes"
	"crypto/sha256"
	"encoding/hex"
	"encoding/xml"
	"errors"
	"fmt"
	"io"
	"os"
	"path/filepath"
	"regexp"
	"unicode/utf8"
)

// A config client's sign-in branding: the name (label), a logo and one
// accent colour, or colours per theme (auth_client_colors.go), on loomcycle's
// own sign-in, invite and reset pages.
//
//	auth:
//	  clients:
//	    loomboard:
//	      label: Loomboard
//	      branding:
//	        logo_file: branding/loomboard.png   # PNG, JPEG, WebP or SVG, ≤ 256 KiB
//	        accent: "#1f6feb"
//
// Only a client declared in config may carry it: a ClientDef is authored by a
// tenant operator, who must not be able to make loomcycle's password page
// look like another organisation's (ResolveAppClient refuses the block).

// maxAppLogoBytes bounds a logo: it is held in memory and served to every
// sign-in page.
const maxAppLogoBytes = 256 << 10

// appAccentRE is the one colour form accepted: it is the only value written
// into the page's CSS, so nothing but six hex digits may reach it.
var appAccentRE = regexp.MustCompile(`^#[0-9a-fA-F]{6}$`)

// AuthClientBranding is a config client's `branding` block.
type AuthClientBranding struct {
	// LogoFile is read at load: relative to the directory of the last config
	// file of the stack (as system_prompt_file), or absolute.
	LogoFile string `yaml:"logo_file,omitempty" json:"logo_file,omitempty"`
	// Accent is the accent of both themes.
	Accent string `yaml:"accent,omitempty" json:"accent,omitempty"`
	// Light and Dark colour the pages in that theme; a theme without a block
	// keeps loomcycle's colours.
	Light *AuthClientColors `yaml:"light,omitempty" json:"light,omitempty"`
	Dark  *AuthClientColors `yaml:"dark,omitempty" json:"dark,omitempty"`
}

// AppBranding is a resolved client's branding. Logo is shared read-only
// between copies of the client.
type AppBranding struct {
	Logo     []byte
	LogoType string
	// LogoETag is a strong ETag of the logo's content.
	LogoETag string
	Accent   string
	AppColors
}

// Colors is the client's colours per theme, nil when it has none.
func (b AppBranding) Colors() *AppColors {
	if b.Light == nil && b.Dark == nil {
		return nil
	}
	return &b.AppColors
}

// HasLogo reports whether the client has a logo to serve.
func (b AppBranding) HasLogo() bool { return len(b.Logo) > 0 }

// resolveAppClientBranding reads and checks a config client's branding.
// configDir is where a relative logo_file resolves.
func resolveAppClientBranding(where, configDir string, b *AuthClientBranding) (AppBranding, error) {
	var out AppBranding
	if b == nil {
		return out, nil
	}
	if b.Accent != "" {
		if !appAccentRE.MatchString(b.Accent) {
			return AppBranding{}, fmt.Errorf("%s.accent: %q is not a colour of the form #rrggbb", where, b.Accent)
		}
		out.Accent = b.Accent
	}
	var err error
	if out.Light, err = resolveAppThemeColors(where+".light", b.Accent, b.Light); err != nil {
		return AppBranding{}, err
	}
	if out.Dark, err = resolveAppThemeColors(where+".dark", b.Accent, b.Dark); err != nil {
		return AppBranding{}, err
	}
	if b.LogoFile == "" {
		return out, nil
	}
	p := b.LogoFile
	if !filepath.IsAbs(p) {
		p = filepath.Join(configDir, p)
	}
	data, err := readBoundedFile(p, maxAppLogoBytes)
	if err != nil {
		return AppBranding{}, fmt.Errorf("%s.logo_file: %w", where, err)
	}
	typ := appLogoType(data)
	if typ == "" {
		return AppBranding{}, fmt.Errorf("%s.logo_file: %s is not a PNG, JPEG, WebP or SVG image", where, p)
	}
	sum := sha256.Sum256(data)
	out.Logo, out.LogoType, out.LogoETag = data, typ, `"`+hex.EncodeToString(sum[:16])+`"`
	return out, nil
}

// readBoundedFile reads a regular file of at most limit bytes. The size is
// checked on the bytes read, not only the stat, so a file that grows while it
// is read is still refused.
func readBoundedFile(p string, limit int64) ([]byte, error) {
	// #nosec G304 -- logo_file from static config, relative to the config dir; a ClientDef cannot set it
	f, err := os.Open(p)
	if err != nil {
		return nil, err
	}
	defer func() { _ = f.Close() }()
	st, err := f.Stat()
	if err != nil {
		return nil, err
	}
	if !st.Mode().IsRegular() {
		return nil, fmt.Errorf("%s is not a regular file", p)
	}
	data, err := io.ReadAll(io.LimitReader(f, limit+1))
	if err != nil {
		return nil, err
	}
	if int64(len(data)) > limit {
		return nil, fmt.Errorf("%s is larger than %d KiB", p, limit>>10)
	}
	if len(data) == 0 {
		return nil, fmt.Errorf("%s is empty", p)
	}
	return data, nil
}

// appLogoType is the media type of a logo, decided by its content: a raster
// by its magic bytes, an SVG by parsing to its root element. "" for anything
// else, whatever the file is called.
func appLogoType(data []byte) string {
	switch {
	case bytes.HasPrefix(data, []byte("\x89PNG\r\n\x1a\n")):
		return "image/png"
	case bytes.HasPrefix(data, []byte{0xff, 0xd8, 0xff}):
		return "image/jpeg"
	case len(data) >= 12 && bytes.Equal(data[:4], []byte("RIFF")) && bytes.Equal(data[8:12], []byte("WEBP")):
		return "image/webp"
	case isSVG(data):
		return "image/svg+xml"
	}
	return ""
}

// isSVG reports whether data is UTF-8 XML whose root element is <svg>.
func isSVG(data []byte) bool {
	if !utf8.Valid(data) {
		return false
	}
	d := xml.NewDecoder(bytes.NewReader(bytes.TrimPrefix(data, []byte("\xef\xbb\xbf"))))
	for {
		tok, err := d.Token()
		if err != nil {
			return false
		}
		switch t := tok.(type) {
		case xml.StartElement:
			return t.Name.Local == "svg"
		case xml.CharData:
			if len(bytes.TrimSpace(t)) > 0 {
				return false
			}
		case xml.ProcInst, xml.Comment, xml.Directive:
		default:
			return false
		}
	}
}

// errBrandingOnRuntimeClient is the refusal of a branding block anywhere but
// a config client.
var errBrandingOnRuntimeClient = errors.New("branding (logo and colours) is set only on a client declared in the server's config (auth.clients); a runtime client shows its label")
