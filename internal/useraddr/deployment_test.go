package useraddr

import "testing"

// RFC IF Q3a: two deployments' ids give the shared tenant two labels, and
// none is the hash of "" every deployment would share.
func TestDeploymentIDLabel_DiffersPerDeploymentAndIsNotTheEmptyHash(t *testing.T) {
	a := DeploymentIDLabel("00112233445566778899aabbccddeeff")
	b := DeploymentIDLabel("ffeeddccbbaa99887766554433221100")
	if a == b {
		t.Fatalf("two deployment ids share the label %q", a)
	}
	for _, l := range []string{a, b} {
		if len(l) != 8 || l == h8("") {
			t.Errorf("label %q: want 8 hex digits other than SHA-256(\"\")'s", l)
		}
	}
}

// RFC IF Q3c: git.author.deployment_label wins over the stored id's label; a
// holder never set, or nil, reads "".
func TestDeploymentLabel_PinOverridesTheStoredID(t *testing.T) {
	d := &DeploymentLabel{}
	if got := d.Resolve(""); got != "" {
		t.Errorf("unset holder resolves to %q, want \"\"", got)
	}
	d.SetID("00112233445566778899aabbccddeeff")
	if got, want := d.Resolve(""), DeploymentIDLabel("00112233445566778899aabbccddeeff"); got != want {
		t.Errorf("Resolve(no pin) = %q, want the stored id's %q", got, want)
	}
	if got := d.Resolve("home-lab"); got != "home-lab" {
		t.Errorf("Resolve(pin) = %q, want the pin", got)
	}
	var nilHolder *DeploymentLabel
	if got := nilHolder.Resolve(""); got != "" {
		t.Errorf("nil holder resolves to %q", got)
	}
}
