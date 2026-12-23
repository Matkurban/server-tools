package rustfs

import (
	"context"
	"encoding/base64"
	"encoding/json"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"
	"time"

	"github.com/Matkurban/server-tools/s3"
)

func TestRustFSDualEndpointSignAndFormData(t *testing.T) {
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		switch {
		case r.Method == http.MethodHead && r.URL.Path == "/openim":
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodHead && r.URL.Path == "/openim/test/hello.txt":
			w.Header().Set("ETag", `"AbCdEf123456"`)
			w.Header().Set("Content-Length", "12")
			w.WriteHeader(http.StatusOK)
		case r.Method == http.MethodGet && r.URL.Path == "/openim/not-exist":
			w.WriteHeader(http.StatusNotFound)
		default:
			w.WriteHeader(http.StatusNotFound)
		}
	}))
	defer srv.Close()

	ctx := context.Background()
	client, err := NewRustFS(ctx, nil, Config{
		Bucket:          "openim",
		Endpoint:        srv.URL,
		SignEndpoint:    "https://server.example.com/im-rustfs-api",
		AccessKeyID:     "rustfs_ak",
		SecretAccessKey: "rustfs_sk",
	})
	if err != nil {
		t.Fatalf("NewRustFS failed: %v", err)
	}
	if client.Engine() != "rustfs" {
		t.Fatalf("expected engine rustfs, got %s", client.Engine())
	}

	info, err := client.StatObject(ctx, "test/hello.txt")
	if err != nil {
		t.Fatalf("StatObject failed: %v", err)
	}
	if info.ETag != "abcdef123456" || info.Size != 12 {
		t.Fatalf("unexpected StatObject info: %+v", info)
	}

	_, err = client.StatObject(ctx, "not-exist")
	if !client.IsNotFound(err) {
		t.Fatalf("expected IsNotFound=true for 404, got err=%v", err)
	}

	putRes, err := client.PresignedPutObject(ctx, "upload/a.bin", 10*time.Minute, nil)
	if err != nil {
		t.Fatalf("PresignedPutObject failed: %v", err)
	}
	if !strings.HasPrefix(putRes.URL, "https://server.example.com/im-rustfs-api/openim/upload/a.bin?") {
		t.Fatalf("unexpected presigned PUT URL: %s", putRes.URL)
	}

	accessURL, err := client.AccessURL(ctx, "test/hello.txt", 10*time.Minute, &s3.AccessURLOption{
		ContentType: "text/plain",
		Filename:    "hello.txt",
	})
	if err != nil {
		t.Fatalf("AccessURL failed: %v", err)
	}
	if !strings.HasPrefix(accessURL, "https://server.example.com/im-rustfs-api/openim/test/hello.txt?") {
		t.Fatalf("unexpected AccessURL: %s", accessURL)
	}

	authSign, err := client.AuthSign(ctx, "upload-1", "multi/file.bin", time.Hour, []int{1, 2})
	if err != nil {
		t.Fatalf("AuthSign failed: %v", err)
	}
	if authSign.URL != "https://server.example.com/im-rustfs-api/openim/multi/file.bin" || len(authSign.Parts) != 2 {
		t.Fatalf("unexpected AuthSign result: %+v", authSign)
	}

	fd, err := client.FormData(ctx, "direct/img.png", 1024, "image/png", 10*time.Minute)
	if err != nil {
		t.Fatalf("FormData failed: %v", err)
	}
	if fd.URL != "https://server.example.com/im-rustfs-api/openim" {
		t.Fatalf("unexpected FormData URL: %s", fd.URL)
	}
	rawPolicy, err := base64.StdEncoding.DecodeString(fd.FormData["policy"])
	if err != nil {
		t.Fatalf("invalid base64 policy: %v", err)
	}
	var doc map[string]any
	if err := json.Unmarshal(rawPolicy, &doc); err != nil {
		t.Fatalf("invalid JSON policy: %v", err)
	}
	if fd.FormData["x-amz-signature"] == "" {
		t.Fatal("missing x-amz-signature in FormData")
	}
}
