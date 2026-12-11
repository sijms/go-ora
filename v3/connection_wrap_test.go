package go_ora

import (
	"context"
	"database/sql/driver"
	"testing"
)

func TestQueryContextWrapResultsetValidation(t *testing.T) {
	conn := &Connection{}
	var typedNil *DataSet
	validRows := &DataSet{}

	for _, tc := range []struct {
		name string
		args []driver.NamedValue
	}{
		{"NoArgs", nil},
		{"EmptyArgs", []driver.NamedValue{}},
		{"NonRowsArg", []driver.NamedValue{{Ordinal: 1, Value: "not-rows"}}},
		{"UntypedNilArg", []driver.NamedValue{{Ordinal: 1, Value: nil}}},
		{"TypedNilRowsArg", []driver.NamedValue{{Ordinal: 1, Value: typedNil}}},
		{"ExtraArgs", []driver.NamedValue{{Ordinal: 1, Value: validRows}, {Ordinal: 2, Value: "extra"}}},
	} {
		t.Run(tc.name, func(t *testing.T) {
			rows, err := conn.QueryContext(context.Background(), wrapResultset, tc.args)
			if err == nil || rows != nil {
				t.Errorf("QueryContext(%q, %s) = (%v, %v), want (nil, error)", wrapResultset, tc.name, rows, err)
			}
		})
	}

	rows, err := conn.QueryContext(context.Background(), wrapResultset, []driver.NamedValue{{Ordinal: 1, Value: validRows}})
	if err != nil {
		t.Fatalf("QueryContext(%q, valid) unexpected error: %v", wrapResultset, err)
	}
	if rows != validRows {
		t.Errorf("QueryContext(%q, valid) returned %v, want %v", wrapResultset, rows, validRows)
	}
}
