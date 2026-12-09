package postgres

import (
	"database/sql/driver"
	"reflect"
	"testing"
)

func TestPostgresTextArgsReplacesNUL(t *testing.T) {
	for _, tc := range []struct {
		name string
		in   []driver.NamedValue
		want []driver.NamedValue
	}{
		{
			name: "string with NUL",
			in:   []driver.NamedValue{{Ordinal: 1, Value: "bin\x00ary\x00"}},
			want: []driver.NamedValue{{Ordinal: 1, Value: "bin�ary�"}},
		},
		{
			name: "only text values change",
			in:   []driver.NamedValue{{Ordinal: 1, Value: []byte("a\x00b")}, {Ordinal: 2, Value: int64(0)}, {Ordinal: 3, Value: nil}, {Ordinal: 4, Value: "x\x00"}},
			want: []driver.NamedValue{{Ordinal: 1, Value: []byte("a\x00b")}, {Ordinal: 2, Value: int64(0)}, {Ordinal: 3, Value: nil}, {Ordinal: 4, Value: "x�"}},
		},
		{
			name: "no NUL",
			in:   []driver.NamedValue{{Ordinal: 1, Value: "plain"}, {Ordinal: 2, Value: "\\u0000"}},
			want: []driver.NamedValue{{Ordinal: 1, Value: "plain"}, {Ordinal: 2, Value: "\\u0000"}},
		},
	} {
		t.Run(tc.name, func(t *testing.T) {
			original := append([]driver.NamedValue(nil), tc.in...)
			got := postgresTextArgs(tc.in)
			if !reflect.DeepEqual(got, tc.want) {
				t.Fatalf("postgresTextArgs() = %#v, want %#v", got, tc.want)
			}
			if !reflect.DeepEqual(tc.in, original) {
				t.Fatalf("postgresTextArgs mutated its input: %#v, want %#v", tc.in, original)
			}
		})
	}
}
