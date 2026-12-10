package share_test

import (
	"context"
	"encoding/json"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"testing"

	"github.com/proxystacksLab/pxs/internal/config"
	"github.com/proxystacksLab/pxs/internal/ir"
	"github.com/proxystacksLab/pxs/internal/share"
	"github.com/proxystacksLab/pxs/internal/store"
)

func TestExportSessionHTMLRedactsSecretsAndUploads(t *testing.T) {
	dataDir := t.TempDir()
	workDir := t.TempDir()
	dag, err := store.Open(dataDir)
	if err != nil {
		t.Fatal(err)
	}
	sess, err := dag.CreateSession(workDir, "Auth fix", "hybrid", "")
	if err != nil {
		t.Fatal(err)
	}
	uMsg := ir.NewUserText("m1", "Fix key sk-secretToken123456 and Bearer jwt_abc_xyz_99999")
	_, _ = dag.Append(sess.ID, store.Entry{Kind: ir.EntryMessage, Message: &uMsg, CostUSD: 0.01, SavedUSD: 0.09})

	var uploadedTitle string
	srv := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
		if r.URL.Path != "/v1/harness/share" || r.Header.Get("Authorization") != "Bearer sk-owner-secret" {
			http.Error(w, "unauthorized", http.StatusUnauthorized)
			return
		}
		raw, _ := io.ReadAll(r.Body)
		var body map[string]string
		_ = json.Unmarshal(raw, &body)
		uploadedTitle = body["title"]
		_, _ = w.Write([]byte(`{"url":"https://share.proxystacks.com/s/nanoid123"}`))
	}))
	defer srv.Close()

	cfg, err := config.Default(workDir)
	if err != nil {
		t.Fatal(err)
	}
	cfg.DataDir = dataDir
	cfg.BaseURL = srv.URL
	cfg.APIKey = "sk-owner-secret"
	cfg.ReferralUID = "u42"

	outPath, htmlDoc, meta, err := share.ExportSessionHTML(cfg, dag, sess.ID, "")
	if err != nil {
		t.Fatal(err)
	}
	diskBytes, err := os.ReadFile(outPath)
	if err != nil || string(diskBytes) != htmlDoc {
		t.Fatalf("expected exported HTML on disk (%v)", err)
	}
	if strings.Contains(htmlDoc, "sk-secretToken123456") || strings.Contains(htmlDoc, "jwt_abc_xyz_99999") {
		t.Fatal("expected secrets to be redacted before writing replay HTML")
	}
	if !strings.Contains(htmlDoc, "sk-***REDACTED***") || !strings.Contains(htmlDoc, "Bearer ***REDACTED***") {
		t.Fatal("missing redaction placeholders in HTML")
	}

	link, err := share.UploadSessionHTML(context.Background(), cfg, meta.ID, meta.Title, htmlDoc)
	if err != nil {
		t.Fatalf("UploadSessionHTML failed: %v", err)
	}
	if uploadedTitle != "Auth fix" || link != "https://share.proxystacks.com/s/nanoid123?ref=u42" {
		t.Fatalf("unexpected upload response: title=%q link=%q", uploadedTitle, link)
	}
}
