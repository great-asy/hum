package main

import (
	"bytes"
	"context"
	"io"
	"math/rand/v2"
	"os"
	"path/filepath"
	"strings"
	"testing"
	"time"

	"github.com/airingursb/hum/internal/apierr"
	"github.com/airingursb/hum/internal/client"
	"github.com/airingursb/hum/internal/client/clienttest"
)

// hum write over 100 MB goes up as a multipart upload (D46), from a file
// or from stdin spooled to a temporary file, with progress on stderr.

// bigContent is a little over the PUT limit: 13 parts of 8 MiB.
func bigContent() string {
	block := make([]byte, 65521)
	rng := rand.New(rand.NewPCG(3, 4))
	for i := range block {
		block[i] = byte(rng.Uint32())
	}
	size := client.MaxUploadSize + 3<<20 + 7
	return strings.Repeat(string(block), size/len(block)+1)[:size]
}

func TestWriteMultipart(t *testing.T) {
	srv := clienttest.New(nil)
	defer srv.Close()
	srv.SetMultipart(clienttest.MultipartOptions{PartSize: 8 << 20})
	r := run(t, srv, nil, "", "draft", "new", "huge", "--paths", "/hum/")
	id := r.out(t)["draft_id"].(string)
	data := bigContent()
	blob := clienttest.Blob(data)
	file := filepath.Join(t.TempDir(), "big.bin")
	if err := os.WriteFile(file, []byte(data), 0o644); err != nil {
		t.Fatal(err)
	}

	r = run(t, srv, env{"HUM_DRAFT": id}, "", "write", "/hum/big.bin", "--from", file, "-H")
	if r.code != 0 || !strings.Contains(r.stdout, "uploaded "+itoa(int64(len(data)))+" bytes as "+blob+" in 13 parts\n") ||
		!strings.Contains(r.stdout, "wrote /hum/big.bin to "+id+" (add), now rev 1") {
		t.Fatalf("write: exit %d: %s\n%s", r.code, r.stdout, r.stderr)
	}
	for _, line := range []string{
		"hum: uploading /hum/big.bin: 0% (0 of 103 MiB, 0 of 13 parts)\n",
		"hum: uploading /hum/big.bin: 100% (103 of 103 MiB, 13 of 13 parts)\n",
		"hum: /hum/big.bin sent; waiting for the server to verify it\n",
	} {
		if !strings.Contains(r.stderr, line) {
			t.Fatalf("stderr lacks %q:\n%s", line, r.stderr)
		}
	}
	if n := strings.Count(r.stderr, "hum: uploading "); n < 3 || n > 11 {
		t.Fatalf("%d progress lines:\n%s", n, r.stderr)
	}
	if ups := srv.MultipartUploads(); len(ups) != 1 || ups[0].State != "verified" || ups[0].Path != "/hum/big.bin" {
		t.Fatalf("uploads: %+v", ups)
	}

	// Piped on stdin: spooled to a temporary file, then the same upload.
	// The draft already has the content, so nothing is sent again.
	r = run(t, srv, env{"HUM_DRAFT": id}, data, "write", "/hum/copy.bin", "-H")
	if r.code != 0 || !strings.Contains(r.stdout, blob+" ("+itoa(int64(len(data)))+" bytes) is already in "+id) {
		t.Fatalf("stdin: exit %d: %s\n%s", r.code, r.stdout, r.stderr)
	}
	// Other content on stdin goes up in parts.
	other := "x" + data[1:]
	r = run(t, srv, env{"HUM_DRAFT": id}, other, "write", "/hum/other.bin")
	if r.code != 0 || r.out(t)["rev"] != float64(3) {
		t.Fatalf("stdin upload: exit %d: %s\n%s", r.code, r.stdout, r.stderr)
	}
	if ups := srv.MultipartUploads(); len(ups) != 2 || ups[1].SHA256 != clienttest.Blob(other) || ups[1].State != "verified" {
		t.Fatalf("uploads: %+v", ups)
	}
	if staged := srv.Staged(id)[clienttest.Blob(other)]; staged != other {
		t.Fatal("stdin content not staged as piped")
	}
}

// 100 MB goes by PUT and one byte more in parts, the same from a file and
// from stdin.
func TestWriteMultipartThreshold(t *testing.T) {
	data := bigContent()
	for _, tc := range []struct {
		name      string
		size      int
		multipart bool
	}{
		{"one byte under", client.MaxUploadSize - 1, false},
		{"at the limit", client.MaxUploadSize, false},
		{"one byte over", client.MaxUploadSize + 1, true},
	} {
		for _, from := range []string{"file", "stdin"} {
			t.Run(tc.name+"/"+from, func(t *testing.T) {
				srv := clienttest.New(nil)
				defer srv.Close()
				id := run(t, srv, nil, "", "draft", "new", "edge", "--paths", "/hum/").out(t)["draft_id"].(string)
				content, stdin, args := data[:tc.size], "", []string{"write", "/hum/edge.bin"}
				if from == "file" {
					file := filepath.Join(t.TempDir(), "edge.bin")
					if err := os.WriteFile(file, []byte(content), 0o644); err != nil {
						t.Fatal(err)
					}
					args = append(args, "--from", file)
				} else {
					stdin = content
				}
				r := run(t, srv, env{"HUM_DRAFT": id}, stdin, args...)
				if r.code != 0 || r.out(t)["rev"] != float64(1) {
					t.Fatalf("exit %d: %s\n%s", r.code, r.stdout, r.stderr)
				}
				ups := srv.MultipartUploads()
				if got := len(ups) == 1; got != tc.multipart || len(ups) > 1 {
					t.Fatalf("multipart %v, want %v: %+v", got, tc.multipart, ups)
				}
				if tc.multipart && (ups[0].Size != int64(tc.size) || ups[0].PartCount != 7) {
					t.Fatalf("upload: %+v", ups[0])
				}
				if staged := srv.Staged(id)[clienttest.Blob(content)]; staged != content {
					t.Fatal("content not staged as given")
				}
			})
		}
	}
}

// Ctrl-C while the parts go up: hum write fails with the JSON error, gives
// the upload up, writes nothing to the draft and leaves no temporary copy
// of stdin behind.
func TestWriteMultipartInterrupted(t *testing.T) {
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	srv := clienttest.New(nil)
	defer srv.Close()
	srv.SetMultipart(clienttest.MultipartOptions{PartSize: 1 << 20})
	id := run(t, srv, nil, "", "draft", "new", "stop", "--paths", "/hum/").out(t)["draft_id"].(string)
	ctx, cancel := context.WithCancel(context.Background())
	defer cancel()
	go func() {
		for ctx.Err() == nil {
			if ups := srv.MultipartUploads(); len(ups) == 1 && len(ups[0].PartsHeld) > 0 {
				cancel()
			}
			time.Sleep(time.Millisecond)
		}
	}()
	r := runCtx(t, ctx, srv, env{"HUM_DRAFT": id}, bigContent(), "write", "/hum/big.bin")
	if r.code == 0 || r.errCode(t) != "UNAVAILABLE" || !strings.Contains(r.stdout, "interrupted") {
		t.Fatalf("exit %d: %s\n%s", r.code, r.stdout, r.stderr)
	}
	if ups := srv.MultipartUploads(); len(ups) != 1 || ups[0].State != "void" || ups[0].VoidReason != "aborted" {
		t.Fatalf("not given up: %+v", ups)
	}
	for _, q := range srv.Requests() {
		if strings.HasSuffix(q.Path, "/complete") || strings.HasSuffix(q.Path, "/changes") {
			t.Fatalf("%s %s after the interrupt", q.Method, q.Path)
		}
	}
	left, err := filepath.Glob(filepath.Join(tmp, "hum-*"))
	if err != nil {
		t.Fatal(err)
	}
	for _, f := range left {
		if !strings.HasPrefix(filepath.Base(f), "hum-fake-parts-") {
			t.Fatalf("temporary copy left behind: %s", f)
		}
	}
}

// zeros is n bytes of piped input that is not in memory.
type zeros struct{ n int64 }

func (z *zeros) Read(p []byte) (int, error) {
	if z.n == 0 {
		return 0, io.EOF
	}
	n := min(int64(len(p)), z.n)
	clear(p[:n])
	z.n -= n
	return int(n), nil
}

// Stdin of 2 GiB is spooled; one byte more is TOO_LARGE and its temporary
// copy is removed. Writes 4 GiB to the temporary directory, so only with
// HUM_TEST_BIG=1.
func TestWriteStdinTwoGiB(t *testing.T) {
	if os.Getenv("HUM_TEST_BIG") != "1" {
		t.Skip("HUM_TEST_BIG not set")
	}
	tmp := t.TempDir()
	t.Setenv("TMPDIR", tmp)
	for _, over := range []int64{0, 1} {
		a := &app{stdin: &zeros{n: client.MaxMultipartSize + over}, stdout: &bytes.Buffer{}, stderr: &bytes.Buffer{}}
		src, err := a.openContent(context.Background(), "write", "/hum/big.bin", "")
		if over == 0 {
			if err != nil || src.size != client.MaxMultipartSize {
				t.Fatalf("2 GiB: %v", err)
			}
			src.close()
		} else if ce, ok := client.AsError(err); !ok || ce.Code != apierr.TooLarge {
			t.Fatalf("2 GiB + 1: %v", err)
		}
		if left, _ := filepath.Glob(filepath.Join(tmp, "*")); len(left) != 0 {
			t.Fatalf("left behind: %v", left)
		}
	}
}
