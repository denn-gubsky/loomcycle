package config

import (
	"bytes"
	"os"
	"path/filepath"
	"strings"
	"testing"
)

// pngLogo is a PNG signature followed by filler: the type is decided by the
// magic bytes alone.
var pngLogo = append([]byte("\x89PNG\r\n\x1a\n"), bytes.Repeat([]byte{0}, 32)...)

// loadBrandedClient writes a config naming logo (relative to the config's
// directory) with the given branding lines and loads it.
func loadBrandedClient(t *testing.T, logoName string, logo []byte, branding string) (*Config, error) {
	t.Helper()
	dir := t.TempDir()
	if logoName != "" {
		if err := os.MkdirAll(filepath.Join(dir, "branding"), 0o700); err != nil {
			t.Fatal(err)
		}
		if err := os.WriteFile(filepath.Join(dir, "branding", logoName), logo, 0o600); err != nil {
			t.Fatal(err)
		}
	}
	p := filepath.Join(dir, "c.yaml")
	body := `
auth:
  clients:
    loomboard:
      kind: public
      label: Loomboard
      redirect_uris: [https://board.example.com/auth/callback]
      branding:
` + branding
	if err := os.WriteFile(p, []byte(body), 0o600); err != nil {
		t.Fatal(err)
	}
	return Load(p)
}

func TestAuthClientBranding_LoadsLogoRelativeToTheConfigDirAndAccent(t *testing.T) {
	c, err := loadBrandedClient(t, "loomboard.img", pngLogo, `        logo_file: branding/loomboard.img
        accent: "#1f6feb"
`)
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	cl, ok := c.ResolvedAuth.Client("loomboard")
	if !ok {
		t.Fatal("client not resolved")
	}
	b := cl.Branding
	if !bytes.Equal(b.Logo, pngLogo) || b.LogoType != "image/png" || b.Accent != "#1f6feb" ||
		!strings.HasPrefix(b.LogoETag, `"`) || len(b.LogoETag) != 34 {
		t.Fatalf("branding = %+v", b)
	}
}

func TestAuthClientBranding_AcceptsAnAbsoluteLogoPath(t *testing.T) {
	abs := filepath.Join(t.TempDir(), "logo.svg")
	if err := os.WriteFile(abs, []byte(`<?xml version="1.0"?><!-- logo --><svg xmlns="http://www.w3.org/2000/svg"/>`), 0o600); err != nil {
		t.Fatal(err)
	}
	c, err := loadBrandedClient(t, "", nil, "        logo_file: "+abs+"\n")
	if err != nil {
		t.Fatalf("load: %v", err)
	}
	cl, _ := c.ResolvedAuth.Client("loomboard")
	if cl.Branding.LogoType != "image/svg+xml" || cl.Branding.Accent != "" {
		t.Fatalf("branding = %+v", cl.Branding)
	}
}

func TestAuthClientBranding_ALoadRefusesABadAccentOrLogo(t *testing.T) {
	big := append(append([]byte{}, pngLogo...), bytes.Repeat([]byte{0}, maxAppLogoBytes)...)
	for name, tc := range map[string]struct {
		logo     []byte
		branding string
		want     string
	}{
		"colour name":      {nil, "        accent: blue\n", "accent"},
		"short hex":        {nil, "        accent: \"#fff\"\n", "accent"},
		"css injection":    {nil, "        accent: \"#1f6feb; background: url(x)\"\n", "accent"},
		"missing logo":     {nil, "        logo_file: branding/none.png\n", "logo_file"},
		"oversized logo":   {big, "        logo_file: branding/logo.png\n", "larger than 256 KiB"},
		"gif named png":    {[]byte("GIF89a\x01\x00\x01\x00"), "        logo_file: branding/logo.png\n", "not a PNG, JPEG, WebP or SVG"},
		"html named svg":   {[]byte("<html><script>alert(1)</script></html>"), "        logo_file: branding/logo.png\n", "not a PNG, JPEG, WebP or SVG"},
		"empty logo":       {[]byte{}, "        logo_file: branding/logo.png\n", "empty"},
		"text before root": {[]byte("hello <svg/>"), "        logo_file: branding/logo.png\n", "not a PNG, JPEG, WebP or SVG"},
	} {
		logoName := ""
		if tc.logo != nil {
			logoName = "logo.png"
		}
		_, err := loadBrandedClient(t, logoName, tc.logo, tc.branding)
		if err == nil || !strings.Contains(err.Error(), "auth.clients.loomboard.branding") || !strings.Contains(err.Error(), tc.want) {
			t.Errorf("%s: err = %v, want a refusal naming the key and %q", name, err, tc.want)
		}
	}
}

func TestAppLogoType_DecidesByContentNotName(t *testing.T) {
	for want, data := range map[string][]byte{
		"image/png":     pngLogo,
		"image/jpeg":    {0xff, 0xd8, 0xff, 0xe0, 0, 0x10},
		"image/webp":    []byte("RIFF\x10\x00\x00\x00WEBPVP8 "),
		"image/svg+xml": []byte("\xef\xbb\xbf\n<!DOCTYPE svg><svg viewBox='0 0 1 1'><rect/></svg>"),
		"":              []byte("RIFF\x10\x00\x00\x00WAVEfmt "),
	} {
		if got := appLogoType(data); got != want {
			t.Errorf("appLogoType(%q) = %q, want %q", data[:min(len(data), 12)], got, want)
		}
	}
}

// A runtime client (ClientDef) keeps its name only: every ClientDef write and
// stored-def read goes through ResolveAppClient, which refuses the block.
func TestResolveAppClient_RefusesBrandingOnARuntimeClient(t *testing.T) {
	_, err := ResolveAppClient("client", "board", AuthClientConfig{Kind: "public",
		RedirectURIs: []string{"https://board.example.com/cb"}, Branding: &AuthClientBranding{Accent: "#1f6feb"}})
	if err == nil || !strings.Contains(err.Error(), "client.branding") || !strings.Contains(err.Error(), "auth.clients") {
		t.Fatalf("err = %v, want the branding refusal", err)
	}
}
