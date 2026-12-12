package main

import (
	"reflect"
	"testing"
)

func TestExtractConfigFlag(t *testing.T) {
	tests := []struct {
		name string
		args []string
		path string
		want []string
	}{
		{name: "before command", args: []string{"--config", "/etc/nerv.yaml", "serve"}, path: "/etc/nerv.yaml", want: []string{"serve"}},
		{name: "after command", args: []string{"serve", "--config=/etc/nerv.yaml"}, path: "/etc/nerv.yaml", want: []string{"serve"}},
		{name: "no config", args: []string{"serve", "--addr", ":8080"}, want: []string{"serve", "--addr", ":8080"}},
	}
	for _, tt := range tests {
		t.Run(tt.name, func(t *testing.T) {
			path, got, err := extractConfigFlag(tt.args)
			if err != nil {
				t.Fatal(err)
			}
			if path != tt.path || !reflect.DeepEqual(got, tt.want) {
				t.Fatalf("extractConfigFlag() = (%q, %#v), want (%q, %#v)", path, got, tt.path, tt.want)
			}
		})
	}
}

func TestExtractConfigFlagRequiresPath(t *testing.T) {
	for _, args := range [][]string{{"serve", "--config"}, {"serve", "--config="}} {
		if _, _, err := extractConfigFlag(args); err == nil {
			t.Errorf("extractConfigFlag(%q) accepted missing path", args)
		}
	}
}
