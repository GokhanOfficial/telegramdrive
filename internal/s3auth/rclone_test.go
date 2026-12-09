package s3auth_test

import (
	"context"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"os/exec"
	"path/filepath"
	"testing"
	"time"
)

func TestRclonePutObject(t *testing.T) {
	binary, err := exec.LookPath("rclone")
	if err != nil {
		t.Skip("rclone is not installed")
	}
	dir := t.TempDir()
	source := filepath.Join(dir, "payload")
	if err := os.WriteFile(source, []byte(fixturePayload), 0600); err != nil {
		t.Fatal(err)
	}
	for _, tt := range []struct {
		mode, hashHeader          string
		unsigned, presigned, deny bool
	}{
		{mode: "unsigned", hashHeader: "UNSIGNED-PAYLOAD", unsigned: true},
		{mode: "unsigned disabled", hashHeader: "UNSIGNED-PAYLOAD", unsigned: true, deny: true},
		{mode: "presigned", presigned: true},
	} {
		t.Run(tt.mode, func(t *testing.T) {
			v := fixtureVerifier()
			v.Now = nil
			v.AllowUnsignedPayload = (tt.unsigned || tt.presigned) && !tt.deny
			verified := make(chan error, 1)
			server := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
				err := func() error {
					if r.Method != http.MethodPut || r.URL.Path != "/examplebucket/space + # €.txt" {
						return fmt.Errorf("unexpected request: %s %s", r.Method, r.URL.Path)
					}
					if got := r.Header.Get("X-Amz-Content-Sha256"); got != tt.hashHeader {
						return fmt.Errorf("payload hash header = %q, want %q", got, tt.hashHeader)
					}
					if got := r.URL.Query().Has("X-Amz-Signature"); got != tt.presigned {
						return fmt.Errorf("presigned query = %t", got)
					}
					result, err := v.Verify(r)
					if err != nil {
						return err
					}
					defer result.Body.Close()
					payload, err := io.ReadAll(result.Body)
					if err != nil {
						return err
					}
					if err := result.Body.Finish(); err != nil {
						return err
					}
					if string(payload) != fixturePayload || result.Principal != "example-owner" {
						return fmt.Errorf("unexpected payload or principal")
					}
					return nil
				}()
				select {
				case verified <- err:
				default:
				}
				if err != nil {
					http.Error(w, err.Error(), http.StatusForbidden)
					return
				}
				w.Header().Set("ETag", `"d447d0e8f289f16a12ff6027ce77c258"`)
				w.WriteHeader(http.StatusOK)
			}))
			defer server.Close()
			ctx, cancel := context.WithTimeout(context.Background(), 15*time.Second)
			defer cancel()
			cmd := exec.CommandContext(ctx, binary, "copyto", source, "tests3:examplebucket/space + # €.txt",
				"--config", os.DevNull, "--s3-no-check-bucket", "--s3-no-head", "--no-check-dest",
				"--retries", "1", "--low-level-retries", "1",
				fmt.Sprintf("--s3-use-unsigned-payload=%t", tt.unsigned),
				fmt.Sprintf("--s3-use-presigned-request=%t", tt.presigned))
			cmd.Env = []string{
				"RCLONE_CONFIG_TESTS3_TYPE=s3", "RCLONE_CONFIG_TESTS3_PROVIDER=Other",
				"RCLONE_CONFIG_TESTS3_ACCESS_KEY_ID=" + fixtureKey,
				"RCLONE_CONFIG_TESTS3_SECRET_ACCESS_KEY=" + fixtureSecret,
				"RCLONE_CONFIG_TESTS3_REGION=us-east-1", "RCLONE_CONFIG_TESTS3_ENDPOINT=" + server.URL,
			}
			output, runErr := cmd.CombinedOutput()
			select {
			case err := <-verified:
				if tt.deny {
					if err == nil || runErr == nil {
						t.Fatalf("unsigned upload accepted: verifier = %v, rclone = %v", err, runErr)
					}
				} else if err != nil || runErr != nil {
					t.Fatalf("verifier = %v, rclone = %v\n%s", err, runErr, output)
				}
			default:
				t.Fatalf("rclone did not reach test server: %v\n%s", runErr, output)
			}
		})
	}
}
