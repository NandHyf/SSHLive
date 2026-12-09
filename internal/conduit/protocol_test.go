package conduit

import (
	"bytes"
	"encoding/base64"
	"testing"
)

func TestFrameRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	in := Request{Op: OpApply, Host: "1.2.3.4", Port: 22, SessionID: "s1", Argv: []string{"echo", "hi"}}
	if err := WriteFrame(&buf, in); err != nil {
		t.Fatal(err)
	}
	var out Request
	if err := ReadFrame(&buf, &out); err != nil {
		t.Fatal(err)
	}
	if out.Host != in.Host || out.Port != in.Port || len(out.Argv) != 2 || out.Argv[0] != "echo" {
		t.Fatalf("bad roundtrip: %+v", out)
	}
}

func TestRequestValidate(t *testing.T) {
	good := Request{Op: OpApply, Host: "h", Port: 22, Argv: []string{"x"}}
	if err := good.Validate(); err != nil {
		t.Fatalf("good rejected: %v", err)
	}
	bad := []Request{
		{Op: "nope", Host: "h", Port: 22, Argv: []string{"x"}},
		{Op: OpApply, Host: "", Port: 22, Argv: []string{"x"}},
		{Op: OpApply, Host: "h", Port: 0, Argv: []string{"x"}},
		{Op: OpApply, Host: "h", Port: 22},
	}
	for i, q := range bad {
		if err := q.Validate(); err == nil {
			t.Fatalf("bad[%d] accepted", i)
		}
	}
}

func TestStreamWriterChunks(t *testing.T) {
	var buf bytes.Buffer
	sw := NewStreamWriter(&buf, "stdout")
	payload := bytes.Repeat([]byte("x"), 100)
	if _, err := sw.Write(payload); err != nil {
		t.Fatal(err)
	}
	if err := sw.Close(); err != nil {
		t.Fatal(err)
	}
	var resp Response
	if err := ReadFrame(&buf, &resp); err != nil {
		t.Fatal(err)
	}
	got, err := DecodeData(resp.Data)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Equal(got, payload) || resp.Type != "stdout" {
		t.Fatalf("bad stream: type=%s len=%d", resp.Type, len(got))
	}
	// base64 解码正确性自检
	if resp.Data == base64.StdEncoding.EncodeToString(payload) {
		// ok
	}
}
