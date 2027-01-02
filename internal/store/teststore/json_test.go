package teststore

import "testing"

func TestCanonicalJSON_DiffersOnlyWhereTheValueDoes(t *testing.T) {
	for name, c := range map[string]struct{ in, want string }{
		"spacing and key order go":     {`{"b": [1, 2], "a": "x y"}`, `{"a":"x y","b":[1,2]}`},
		"array order stays":            {`[2, 1]`, `[2,1]`},
		"a large integer stays exact":  {`{"n": 9007199254740993}`, `{"n":9007199254740993}`},
		"markup is not escaped":        {`"<a&b>"`, `"<a&b>"`},
		"text that is not JSON stays":  {`{"a": `, `{"a": `},
		"a second value is not hidden": {`{"a": 1} {"b": 2}`, `{"a": 1} {"b": 2}`},
	} {
		if got := CanonicalJSON(c.in); got != c.want {
			t.Errorf("%s: CanonicalJSON(%s) = %s, want %s", name, c.in, got, c.want)
		}
	}
}
