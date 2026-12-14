package web

import (
	"bytes"
	"context"
	"mime/multipart"
	"net/http/httptest"
	"testing"
	"testing/synctest"
	"time"

	"github.com/sartoopjj/thefeed/internal/tgbridge"
)

func TestTelUploadValidation(t *testing.T) {
	const valid = `{"peer":{"kind":"group","id":"7"},"caption":"caption","replyTo":4,"randomId":"9223372036854775807"}`
	cases := []struct {
		name, meta   string
		size, status int
	}{
		{"accepted", valid, 2048, 200},
		{"stream", valid, 2048, 200},
		{"unconfirmed", valid, 2048, 200},
		{"max-size", valid, telUploadMaxBytes, 200},
		{"oversized", valid, telUploadMaxBytes + 1, 413},
		{"empty", valid, 0, 400},
		{"unsupported-peer", `{"peer":{"kind":"unknown","id":"7"},"randomId":"9"}`, 1, 400},
		{"missing-dedup-id", `{"peer":{"kind":"group","id":"7"}}`, 1, 400},
		{"readonly", `{"peer":{"kind":"group","id":"7","readOnly":true},"randomId":"9"}`, 1, 400},
	}
	for _, tc := range cases {
		t.Run(tc.name, func(t *testing.T) {
			data := bytes.Repeat([]byte{0x00}, tc.size)
			var body bytes.Buffer
			form := multipart.NewWriter(&body)
			if err := form.WriteField("meta", tc.meta); err != nil {
				t.Fatal(err)
			}
			file, err := form.CreateFormFile("file", "attachment.bin")
			if err != nil {
				t.Fatal(err)
			}
			if _, err := file.Write(data); err != nil {
				t.Fatal(err)
			}
			if err := form.Close(); err != nil {
				t.Fatal(err)
			}
			r := httptest.NewRequest("POST", "/api/tel/upload", &body)
			r.Header.Set("Content-Type", form.FormDataContentType())
			if tc.name == "stream" || tc.name == "unconfirmed" {
				r.Header.Set("Accept", "application/x-ndjson")
			}
			w := httptest.NewRecorder()
			h := &telHub{}
			called := false
			h.serveUpload(w, r, func(_ context.Context, peer tgbridge.Peer, name, mimeType, caption string, got []byte, id int64, reply int, progress tgbridge.UploadProgress) (tgbridge.Sent, error) {
				called = true
				if peer.ID != 7 || id != 9223372036854775807 || reply != 4 || caption != "caption" || name != "attachment.bin" || mimeType != "application/octet-stream" || !bytes.Equal(data, got) {
					t.Error("upload arguments were modified")
				}
				if progress != nil {
					if err := progress(1024); err != nil {
						t.Fatal(err)
					}
					if err := progress(2048); err != nil {
						t.Fatal(err)
					}
				}
				if tc.name == "unconfirmed" {
					return tgbridge.Sent{}, context.DeadlineExceeded
				}
				return tgbridge.Sent{ID: 99}, nil
			})
			if w.Code != tc.status || called != (tc.status == 200) {
				t.Fatalf("status %d, called %v, response %s", w.Code, called, w.Body.String())
			}
			if tc.name == "stream" {
				const expected = "{\"uploaded\":1024}\n{\"uploaded\":2048}\n{\"date\":0,\"msgId\":99,\"ok\":true}\n"
				if w.Body.String() != expected || !w.Flushed {
					t.Fatalf("unexpected stream: %q", w.Body.String())
				}
			}
			if tc.name == "unconfirmed" {
				const expected = "{\"uploaded\":1024}\n{\"uploaded\":2048}\n{\"ok\":false,\"unconfirmed\":true}\n"
				if w.Body.String() != expected {
					t.Fatalf("unexpected stream: %q", w.Body.String())
				}
			}
		})
	}
}

func TestTelUploadIdleTimeout(t *testing.T) {
	synctest.Test(t, func(t *testing.T) {
		const idle = 15 * time.Minute
		ctx, progress, stop := uploadIdleContext(t.Context(), idle)
		defer stop()
		for _, n := range []int64{16384, 32768, 49152} {
			time.Sleep(idle - time.Minute)
			if err := ctx.Err(); err != nil {
				t.Fatal(err)
			}
			progress(n)
		}
		time.Sleep(idle - time.Minute)
		progress(0)
		progress(49152)
		time.Sleep(time.Minute)
		<-ctx.Done()
		if cause := context.Cause(ctx); cause != context.DeadlineExceeded {
			t.Fatal(cause)
		}
	})
}

func TestTelUploadStartsSavedRelayAfterRestart(t *testing.T) {
	s := newTelTestServer(t)
	// Invalid signing pin makes the real connection path stop before DNS.
	cfg := Config{Domain: "relay.example.com", Key: "fixture", ServerKey: "bad"}
	if err := s.saveProfiles(&ProfileList{
		TelAuthorized: true,
		TelLastServer: chatServerKey(cfg.Domain),
		Profiles:      []Profile{{Config: cfg, Nickname: "Fixture"}},
	}); err != nil {
		t.Fatal(err)
	}
	if err := s.tel.sessionFile().StoreSession(t.Context(), []byte("fixture")); err != nil {
		t.Fatal(err)
	}
	var body bytes.Buffer
	form := multipart.NewWriter(&body)
	if err := form.WriteField("meta", `{"peer":{"kind":"user","id":"7"},"randomId":"123"}`); err != nil {
		t.Fatal(err)
	}
	file, err := form.CreateFormFile("file", "fixture.bin")
	if err != nil {
		t.Fatal(err)
	}
	if _, err := file.Write([]byte{1}); err != nil {
		t.Fatal(err)
	}
	if err := form.Close(); err != nil {
		t.Fatal(err)
	}
	req := httptest.NewRequest("POST", "/api/tel/upload", &body)
	req.Header.Set("Content-Type", form.FormDataContentType())
	req.Header.Set("Accept", "application/x-ndjson")
	w := httptest.NewRecorder()
	s.handleTelUpload(w, req)
	if phase := s.tel.phase.Load(); phase != telPhaseDiscover {
		t.Fatalf("upload skipped relay connection, phase = %v, response = %q", phase, w.Body.String())
	}
	if w.Body.String() != "{\"ok\":false,\"reason\":\"tel_err_generic\"}\n" {
		t.Fatalf("unexpected connection failure response: %q", w.Body.String())
	}
}
