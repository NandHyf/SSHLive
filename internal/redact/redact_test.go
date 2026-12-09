package redact

import (
	"reflect"
	"testing"
)

func TestStringsKnownSecretsOnly(t *testing.T) {
	secrets := []string{"", "sk-abcdef", "tok-123"}
	got := Strings("curl -H Authorization:Bearer tok-123 --token sk-abcdef -p 22", secrets)
	want := "curl -H Authorization:Bearer *** --token *** -p 22"
	if got != want {
		t.Fatalf("Strings = %q, want %q", got, want)
	}
	if got := Strings("nothing to hide", secrets); got != "nothing to hide" {
		t.Fatalf("no-secret case changed: %q", got)
	}
}

func TestArgsDoesNotMutate(t *testing.T) {
	argv := []string{"echo", "token=tok-123", "plain"}
	got := Args(argv, []string{"tok-123"})
	want := []string{"echo", "token=***", "plain"}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Args = %q, want %q", got, want)
	}
	if argv[1] != "token=tok-123" {
		t.Fatalf("input mutated: %q", argv[1])
	}
}

func TestValuesPreservesNonStrings(t *testing.T) {
	in := map[string]any{"argv": []string{"x=tok-123"}, "secret": "tok-123", "exit_code": 3, "channel": int64(9)}
	got := Values(in, []string{"tok-123"})
	want := map[string]any{"argv": []string{"x=***"}, "secret": "***", "exit_code": 3, "channel": int64(9)}
	if !reflect.DeepEqual(got, want) {
		t.Fatalf("Values = %v, want %v", got, want)
	}
	if in["secret"] != "tok-123" {
		t.Fatalf("input mutated: %v", in["secret"])
	}
	if Values(nil, []string{"x"}) != nil {
		t.Fatal("nil map should stay nil")
	}
}
