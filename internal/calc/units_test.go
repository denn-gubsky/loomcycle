package calc

import (
	"math/big"
	"strings"
	"testing"
)

func TestUnits_ConvertAndRefuseByTheirRules(t *testing.T) {
	checkRules(t, []rule{
		{
			name: "a conversion is exact where the definition is",
			exact: []textCase{
				{`convert(5, "mi", "km")`, "8.04672"},
				{`convert(1, "lb", "g")`, "453.59237"},
				{`convert(1, "GiB", "B")`, "1073741824"},
				{`convert(90, "km/h", "m/s")`, "25"},
				{`convert(1, "in", "cm")`, "2.54"},
				{`convert(1, "gal", "L")`, "3.785411784"},
				{`convert(1, "impgal", "L")`, "4.54609"},
				{`convert(1, "kcal", "J")`, "4184"},
				{`convert(1, "kWh", "MJ")`, "3.6"},
				{`convert(1, "atm", "kPa")`, "101.325"},
				{`convert(1, "lbf", "N")`, "4.4482216152605"},
				{`convert(1, "hp", "W")`, "745.69987158227022"},
				{`convert(1, "kg*m/s^2", "N")`, "1"},
				{`convert(1, "m^3", "L")`, "1000"},
				{`convert(1, "m³", "L")`, "1000"},
				{`convert(1, "acre", "m^2")`, "4046.8564224"},
				{`convert(1, "deg", "arcmin")`, "60"},
				{`convert(100, "degC", "degF")`, "212"},
				{`convert(0, "degC", "K")`, "273.15"},
				{`convert(-40, "degF", "degC")`, "-40"},
				{`convert(10, "degC", "degR")`, "509.67"},
				{`convertdelta(10, "degC", "degF")`, "18"},
				{`convertdelta(1, "degC/min", "K/s")`, "0.0166666666666667"},
				{`convert(1, "kB", "b")`, "8000"},
				{`convert(1, "Mbit", "kB")`, "125"},
				{`convert(60, "rpm", "Hz")`, "1"},
				{`convert(1, "1/s", "Hz")`, "1"},
				{`convert(2, "(kg*m)/(s*s)", "N")`, "2"},
				{`convert(1, "km / h", "m/s")`, "0.277777777777778"},
				{`convert([1, 2, [3]], "ft", "in")`, "[12, 24, [36]]"},
				{`convert(1, "dam", "m")`, "10"},
				{`convert(1, "µs", "ns") + convert(1, "us", "ns")`, "2000"},
				{`convert(72, "degF", "degC") * 9`, "200"},
				{`convert(1, "J/K", "J/degR")`, "0.555555555555556"}, // K and degR are absolute, so a compound takes them
				// Case matters: mm and Mm, b and B.
				{`[convert(1, "Mm", "mm"), convert(1, "B", "b")]`, "[1000000000, 8]"},
			},
		},
		{
			name: "a factor of pi or a float input gives a float",
			float: []textCase{
				{`convert(180, "deg", "rad")`, "3.14159265358979"},
				{`convert(sqrt(2), "m", "cm")`, "141.42135623731"},
			},
		},
		{
			name:    "a dimension mismatch names both",
			refuses: map[errCode][]string{codeDimension: {`convert(1, "rad", "1")`, `convert(1, "bit", "1")`}},
			hints:   []failCase{{`convert(1, "lb", "lbf")`, codeDimension, "gn"}},
			details: []failCase{
				{`convert(1, "kg", "m")`, codeDimension, "mass"},
				{`convert(1, "kg", "m")`, codeDimension, "length"},
				{`convert(1, "kg*m", "N")`, codeDimension, "kg*m"},
				{`convert(1, "kg*m", "N")`, codeDimension, "force"},
			},
		},
		{
			name:    "a temperature with an offset in a compound needs convertdelta",
			refuses: map[errCode][]string{codeDimension: {`convert(1, "degF^2", "K^2")`}},
			hints:   []failCase{{`convert(1, "degC/s", "K/s")`, codeDimension, "convertdelta"}},
		},
		{
			name: "an unknown unit suggests near names",
			hints: []failCase{
				{`convert(1, "Km", "m")`, codeUnknownUnit, "km"},
				{`convert(1, "Km", "m")`, codeUnknownUnit, "did you mean km, Em, Gm?"}, // once, though two searches find it
				{`convert(1, "kgs", "m")`, codeUnknownUnit, "kg"},
				{`convert(1, "degF", "C")`, codeUnknownUnit, "degC"},
				{`convert(1, "F", "degC")`, codeUnknownUnit, "degF"},
				{`convert(1, "KB", "m")`, codeUnknownUnit, "KiB"},
				{`convert(1, "kilometers", "m")`, codeUnknownUnit, "km"},
				{`convert(1, "furlongs", "m")`, codeUnknownUnit, "units"}, // nothing near: where to look
			},
		},
		{
			name: "units lists the dimensions and their units",
			text: []textCase{
				{`units("temperature")`, `["K", "degC", "degF", "degR"]`},
			},
			refuses: map[errCode][]string{
				codeUnknownUnit: {`units("colour")`},
				codeType:        {"units(1)", `convert("1", "m", "km")`, `convert(1, 2, "km")`},
				codeUnknownName: {`convert(1, m, "km")`},
			},
		},
	})
}

// Every unit of the table, under every prefix it takes, converts to its
// dimension's coherent unit and back to exactly the value it started from.
func TestUnits_EveryUnitRoundTripsExactly(t *testing.T) {
	v := big.NewRat(123456789, 1000)
	for _, name := range unitNames() {
		u, ok := lookupUnit(name)
		if !ok {
			t.Errorf("%s is listed but does not resolve", name)
			continue
		}
		dim := dimName(u.d)
		base := coherentUnit(t, u.d)
		for _, pair := range [][2]string{{name, base}, {base, name}} {
			c, err := planConversion(pair[0], pair[1], false, args{name: "convert"})
			if err != nil {
				t.Errorf("%s (%s) -> %s: %v", pair[0], dim, pair[1], err)
				continue
			}
			if c.pi != 0 {
				continue // pi multiples are floats by design
			}
			back, err := planConversion(pair[1], pair[0], false, args{name: "convert"})
			if err != nil {
				t.Fatal(err)
			}
			mid := new(big.Rat).Add(new(big.Rat).Mul(v, c.a), c.b)
			got := new(big.Rat).Add(new(big.Rat).Mul(mid, back.a), back.b)
			if got.Cmp(v) != 0 {
				t.Errorf("%s -> %s -> back gives %s, want %s", pair[0], pair[1], got.RatString(), v.RatString())
			}
		}
	}
}

// coherentUnit writes a vector as a compound of base symbols.
func coherentUnit(t *testing.T, d dims) string {
	t.Helper()
	var parts []string
	for i, n := range d {
		if n != 0 {
			parts = append(parts, baseSymbols[i]+"^"+itoa(n))
		}
	}
	if len(parts) == 0 {
		t.Fatal("dimensionless unit in the table")
	}
	return strings.Join(parts, "*")
}

// Every name a unit string may use resolves one way: no symbol is also a
// prefix on another symbol, and no two prefixed forms coincide.
func TestUnits_EveryNameIsUnambiguous(t *testing.T) {
	seen := map[string]bool{}
	for _, n := range unitNames() {
		if seen[n] {
			t.Errorf("%s names two units", n)
		}
		seen[n] = true
	}
	for _, d := range dimensions {
		found := false
		for _, u := range unitTable {
			found = found || u.dim == d.name
		}
		if !found {
			t.Errorf("dimension %s has no unit", d.name)
		}
	}
	for _, u := range unitTable {
		if _, ok := unitIdx.dimOf[u.dim]; !ok {
			t.Errorf("%s names dimension %q, which is not listed", u.sym, u.dim)
		}
	}
}

func TestUnits_PrefixesFollowTheTable(t *testing.T) {
	ok := []string{"mm", "Mm", "km", "kg", "mg", "µg", "ns", "MHz", "kPa", "hPa", "mbar", "kcal", "MWh", "keV",
		"mL", "ml", "kB", "MB", "KiB", "TiB", "Gb", "Gbit", "mK", "mrad", "dam"}
	for _, n := range ok {
		if _, found := lookupUnit(n); !found {
			t.Errorf("%s does not resolve", n)
		}
	}
	bad := []string{"kmi", "kft", "mdegF", "mB", "cB", "Kim", "kkg", "kmile", "Km", "KB"}
	for _, n := range bad {
		if _, found := lookupUnit(n); found {
			t.Errorf("%s resolves, want it refused", n)
		}
	}
}

func TestUnits_MalformedStringsAreRefused(t *testing.T) {
	for _, u := range []string{"", "km//h", "m^", "m^0", "m^13", "m2", "(m", "m)", "*m", "m*", "km h", "m^x",
		"((((((((((m))))))))))", "(m^12)^12", strings.Repeat("m*", 40) + "m"} {
		e := mustFail(t, `convert(1, "`+u+`", "m")`, codeUnknownUnit)
		if !strings.Contains(e.Detail, "not well formed") && !strings.Contains(e.Detail, "bytes") {
			t.Errorf("%q: detail %q", u, e.Detail)
		}
	}
}

func TestUnits_ListsEveryDimension(t *testing.T) {
	r := mustEval(t, "units()")
	if !strings.HasPrefix(r.Text, `["length", "mass", "time", "temperature"`) || r.Shape[0] != len(dimensions) {
		t.Errorf("units() = %s", r.Text)
	}
}
