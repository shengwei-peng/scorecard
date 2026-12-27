// Copyright 2021 Security Scorecard Authors
//
// Licensed under the Apache License, Version 2.0 (the "License");
// you may not use this file except in compliance with the License.
// You may obtain a copy of the License at
//
//      http://www.apache.org/licenses/LICENSE-2.0
//
// Unless required by applicable law or agreed to in writing, software
// distributed under the License is distributed on an "AS IS" BASIS,
// WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
// See the License for the specific language governing permissions and
// limitations under the License.

package gitlabrepo

import (
	"errors"
	"fmt"
	"io"
	"net/http"
	"net/http/httptest"
	"os"
	"strings"
	"sync"
	"testing"

	"github.com/google/go-cmp/cmp"
	"github.com/google/go-cmp/cmp/cmpopts"
	gitlab "gitlab.com/gitlab-org/api/client-go"

	sce "github.com/ossf/scorecard/v5/errors"
)

type listfileTest struct {
	predicate func(string) (bool, error)
	err       error
	outcome   []string
}

type getcontentTest struct {
	err      error
	filename string
	output   []byte
}

func isSortedString(x, y string) bool {
	return x < y
}

func setup(inputFile string) (tarballHandler, error) {
	tempDir, err := os.MkdirTemp("", repoDir)
	if err != nil {
		return tarballHandler{}, fmt.Errorf("test failed to create TempDir: %w", err)
	}
	tempFile, err := os.CreateTemp(tempDir, repoFilename)
	if err != nil {
		return tarballHandler{}, fmt.Errorf("test failed to create TempFile: %w", err)
	}
	testFile, err := os.OpenFile(inputFile, os.O_RDONLY, 0o644)
	if err != nil {
		return tarballHandler{}, fmt.Errorf("unable to open testfile: %w", err)
	}
	if _, err := io.Copy(tempFile, testFile); err != nil {
		return tarballHandler{}, fmt.Errorf("unable to do io.Copy: %w", err)
	}
	tarballHandler := tarballHandler{
		tempDir:     tempDir,
		tempTarFile: tempFile.Name(),
		once:        new(sync.Once),
	}
	tarballHandler.once.Do(func() {
		// We don't want to run the code in tarballHandler.setup(), so if we execute tarballHandler.once.Do() right
		// here, it won't get executed later when setup() is called.
	})
	return tarballHandler, nil
}

//nolint:gocognit
func TestExtractTarball(t *testing.T) {
	t.Parallel()
	testcases := []struct {
		name            string
		inputFile       string
		listfileTests   []listfileTest
		getcontentTests []getcontentTest
	}{
		{
			name:      "Basic",
			inputFile: "testdata/basic.tar.gz",
			listfileTests: []listfileTest{
				{
					// Returns all files in the tarball.
					predicate: func(string) (bool, error) { return true, nil },
					outcome:   []string{"file0", "dir1/file1", "dir1/dir2/file2"},
				},
				{
					// Skips all files inside `dir1/dir2` directory.
					predicate: func(fn string) (bool, error) { return !strings.HasPrefix(fn, "dir1/dir2"), nil },
					outcome:   []string{"file0", "dir1/file1"},
				},
				{
					// Skips all files.
					predicate: func(fn string) (bool, error) { return false, nil },
					outcome:   []string{},
				},
			},
			getcontentTests: []getcontentTest{
				{
					filename: "file0",
					output:   []byte("content0\n"),
				},
				{
					filename: "dir1/file1",
					output:   []byte("content1\n"),
				},
				{
					filename: "dir1/dir2/file2",
					output:   []byte("content2\n"),
				},
				{
					filename: "does/not/exist",
					err:      os.ErrNotExist,
				},
			},
		},
	}

	for _, testcase := range testcases {
		t.Run(testcase.name, func(t *testing.T) {
			t.Parallel()

			// Setup
			handler, err := setup(testcase.inputFile)
			if err != nil {
				t.Fatalf("test setup failed: %v", err)
			}

			// Extract tarball.
			if err := handler.extractTarball(); err != nil {
				t.Fatalf("test failed: %v", err)
			}

			// Test ListFiles API.
			for _, listfiletest := range testcase.listfileTests {
				matchedFiles, err := handler.listFiles(listfiletest.predicate)
				if !errors.Is(err, listfiletest.err) {
					t.Errorf("test failed: expected - %v, got - %v", listfiletest.err, err)
					continue
				}
				if !cmp.Equal(listfiletest.outcome,
					matchedFiles,
					cmpopts.SortSlices(isSortedString)) {
					t.Errorf("test failed: expected - %q, got - %q", listfiletest.outcome, matchedFiles)
				}
			}

			// Test GetFileContent API.
			for _, getcontenttest := range testcase.getcontentTests {
				f, err := handler.getFile(getcontenttest.filename)
				if getcontenttest.err != nil && !errors.Is(err, getcontenttest.err) {
					t.Errorf("test failed: expected - %v, got - %v", getcontenttest.err, err)
				}
				if getcontenttest.err == nil {
					content, err := io.ReadAll(f)
					if err != nil {
						t.Fatalf("unexpected error: %v", err)
					}
					if !cmp.Equal(getcontenttest.output, content) {
						t.Errorf("test failed: expected - %s, got - %s", string(getcontenttest.output), string(content))
					}
				}
			}

			// Test that files get deleted.
			if err := handler.cleanup(); err != nil {
				t.Errorf("test failed: %v", err)
			}
			if _, err := os.Stat(handler.tempDir); !os.IsNotExist(err) {
				t.Errorf("%v", err)
			}
			if len(handler.files) != 0 {
				t.Error("client.files not cleaned up!")
			}
		})
	}
}

func TestApiFunctionHTTPStatus(t *testing.T) {
	t.Parallel()

	t.Run("unexpected statuses return errTarballHTTPStatus", func(t *testing.T) {
		t.Parallel()
		for _, status := range []int{
			http.StatusUnauthorized,
			http.StatusForbidden,
			http.StatusTooManyRequests,
			http.StatusInternalServerError,
			http.StatusServiceUnavailable,
		} {
			t.Run(fmt.Sprintf("status_%d", status), func(t *testing.T) {
				t.Parallel()
				ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(status)
					if _, err := w.Write([]byte(`{"message":"archive unavailable"}`)); err != nil {
						t.Errorf("write response: %v", err)
					}
				}))
				t.Cleanup(ts.Close)

				tempDir := t.TempDir()
				repoFile, err := os.CreateTemp(tempDir, repoFilename)
				if err != nil {
					t.Fatalf("os.CreateTemp: %v", err)
				}
				defer repoFile.Close()

				handler := tarballHandler{
					ctx:     t.Context(),
					once:    new(sync.Once),
					repourl: &Repo{host: "gitlab.com"},
				}
				err = handler.apiFunction(ts.URL, tempDir, repoFile)
				if !errors.Is(err, errTarballHTTPStatus) {
					t.Fatalf("expected errTarballHTTPStatus for HTTP %d, got %v", status, err)
				}
				if !strings.Contains(err.Error(), fmt.Sprintf("%d", status)) {
					t.Fatalf("expected error to include status %d, got %v", status, err)
				}
				if errors.Is(err, errTarballNotFound) {
					t.Fatalf("expected non-not-found error for HTTP %d, got %v", status, err)
				}
			})
		}
	})

	t.Run("400 and 404 return errTarballNotFound", func(t *testing.T) {
		t.Parallel()
		for _, status := range []int{http.StatusBadRequest, http.StatusNotFound} {
			t.Run(fmt.Sprintf("status_%d", status), func(t *testing.T) {
				t.Parallel()
				ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(status)
				}))
				t.Cleanup(ts.Close)

				tempDir := t.TempDir()
				repoFile, err := os.CreateTemp(tempDir, repoFilename)
				if err != nil {
					t.Fatalf("os.CreateTemp: %v", err)
				}
				defer repoFile.Close()

				handler := tarballHandler{
					ctx:     t.Context(),
					once:    new(sync.Once),
					repourl: &Repo{host: "gitlab.com"},
				}
				err = handler.apiFunction(ts.URL, tempDir, repoFile)
				if !errors.Is(err, errTarballNotFound) {
					t.Fatalf("expected errTarballNotFound for HTTP %d, got %v", status, err)
				}
				if errors.Is(err, errTarballHTTPStatus) {
					t.Fatalf("unexpected errTarballHTTPStatus for HTTP %d, got %v", status, err)
				}
			})
		}
	})

	t.Run("200 writes body", func(t *testing.T) {
		t.Parallel()
		const payload = "archive-bytes"
		ts := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusOK)
			if _, err := w.Write([]byte(payload)); err != nil {
				t.Errorf("write response: %v", err)
			}
		}))
		t.Cleanup(ts.Close)

		tempDir := t.TempDir()
		repoFile, err := os.CreateTemp(tempDir, repoFilename)
		if err != nil {
			t.Fatalf("os.CreateTemp: %v", err)
		}
		defer repoFile.Close()

		handler := tarballHandler{
			ctx:     t.Context(),
			once:    new(sync.Once),
			repourl: &Repo{host: "gitlab.com"},
		}
		if err := handler.apiFunction(ts.URL, tempDir, repoFile); err != nil {
			t.Fatalf("apiFunction: %v", err)
		}
		got, err := os.ReadFile(repoFile.Name())
		if err != nil {
			t.Fatalf("os.ReadFile: %v", err)
		}
		if string(got) != payload {
			t.Fatalf("got body %q, want %q", string(got), payload)
		}
	})

	t.Run("redirect to non-200 returns errTarballHTTPStatus", func(t *testing.T) {
		t.Parallel()
		target := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
			w.WriteHeader(http.StatusForbidden)
		}))
		t.Cleanup(target.Close)

		instance := httptest.NewServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			http.Redirect(w, r, target.URL, http.StatusFound)
		}))
		t.Cleanup(instance.Close)

		tempDir := t.TempDir()
		repoFile, err := os.CreateTemp(tempDir, repoFilename)
		if err != nil {
			t.Fatalf("os.CreateTemp: %v", err)
		}
		defer repoFile.Close()

		handler := tarballHandler{
			ctx:     t.Context(),
			once:    new(sync.Once),
			repourl: &Repo{host: "gitlab.com"},
		}
		err = handler.apiFunction(instance.URL, tempDir, repoFile)
		if !errors.Is(err, errTarballHTTPStatus) || !strings.Contains(err.Error(), "403") {
			t.Fatalf("expected HTTP 403 errTarballHTTPStatus after redirect, got %v", err)
		}
	})
}

func TestSetupArchiveDownload(t *testing.T) {
	t.Parallel()

	t.Run("HTTP archive failure propagates error", func(t *testing.T) {
		t.Parallel()
		for _, status := range []int{
			http.StatusForbidden,
			http.StatusTooManyRequests,
			http.StatusServiceUnavailable,
		} {
			t.Run(fmt.Sprintf("status_%d", status), func(t *testing.T) {
				t.Parallel()
				var ciLintCalled bool
				ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
					if strings.HasSuffix(r.URL.Path, "/ci/lint") {
						ciLintCalled = true
					}
					w.WriteHeader(status)
					if _, err := w.Write([]byte(`{"message":"archive unavailable"}`)); err != nil {
						t.Errorf("write response: %v", err)
					}
				}))
				t.Cleanup(ts.Close)

				handler := tarballHandler{httpClient: ts.Client()}
				handler.init(
					t.Context(),
					&Repo{host: strings.TrimPrefix(ts.URL, "https://")},
					&gitlab.Project{ID: 42},
					"abc123",
				)
				files, err := handler.listFiles(func(string) (bool, error) { return true, nil })
				if !errors.Is(err, sce.ErrScorecardInternal) ||
					!strings.Contains(err.Error(), errTarballHTTPStatus.Error()) ||
					!strings.Contains(err.Error(), fmt.Sprintf("%d", status)) {
					t.Fatalf("expected HTTP %d internal error, got files %v and error %v", status, files, err)
				}
				if handler.tempDir != "" {
					t.Fatalf("expected empty tempDir on archive failure, got %q", handler.tempDir)
				}
				if ciLintCalled {
					t.Fatal("expected /ci/lint not to be called after archive download failure")
				}
			})
		}
	})

	t.Run("400 and 404 preserve skip behavior", func(t *testing.T) {
		t.Parallel()
		for _, status := range []int{http.StatusBadRequest, http.StatusNotFound} {
			t.Run(fmt.Sprintf("status_%d", status), func(t *testing.T) {
				t.Parallel()
				ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, _ *http.Request) {
					w.WriteHeader(status)
				}))
				t.Cleanup(ts.Close)

				handler := tarballHandler{httpClient: ts.Client()}
				handler.init(
					t.Context(),
					&Repo{host: strings.TrimPrefix(ts.URL, "https://")},
					&gitlab.Project{ID: 42},
					"abc123",
				)
				files, err := handler.listFiles(func(string) (bool, error) { return true, nil })
				if err != nil {
					t.Fatalf("expected nil error for HTTP %d, got %v", status, err)
				}
				if len(files) != 0 {
					t.Fatalf("expected empty file list for HTTP %d, got %v", status, files)
				}
			})
		}
	})

	t.Run("successful archive and ci lint download", func(t *testing.T) {
		t.Parallel()
		archiveBytes, err := os.ReadFile("testdata/basic.tar.gz")
		if err != nil {
			t.Fatalf("os.ReadFile: %v", err)
		}
		ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			switch {
			case strings.HasSuffix(r.URL.Path, "/repository/archive.tar.gz"):
				w.WriteHeader(http.StatusOK)
				if _, err := w.Write(archiveBytes); err != nil {
					t.Errorf("write archive: %v", err)
				}
			case strings.HasSuffix(r.URL.Path, "/ci/lint"):
				w.WriteHeader(http.StatusOK)
				if _, err := w.Write([]byte(`{"merged_yaml":"stages:\n  - test\n","valid":true}`)); err != nil {
					t.Errorf("write ci lint: %v", err)
				}
			default:
				w.WriteHeader(http.StatusNotFound)
			}
		}))
		t.Cleanup(ts.Close)

		handler := tarballHandler{httpClient: ts.Client()}
		handler.init(
			t.Context(),
			&Repo{host: strings.TrimPrefix(ts.URL, "https://")},
			&gitlab.Project{ID: 42},
			"abc123",
		)
		t.Cleanup(func() {
			if err := handler.cleanup(); err != nil {
				t.Errorf("handler.cleanup: %v", err)
			}
		})

		files, err := handler.listFiles(func(string) (bool, error) { return true, nil })
		if err != nil {
			t.Fatalf("listFiles: %v", err)
		}
		want := []string{"file0", "dir1/file1", "dir1/dir2/file2", "gitlabscorecard_flattened_ci.yaml"}
		if !cmp.Equal(want, files, cmpopts.SortSlices(isSortedString)) {
			t.Fatalf("listFiles mismatch (-want +got):\n%s", cmp.Diff(want, files, cmpopts.SortSlices(isSortedString)))
		}
	})

	t.Run("ci lint 403 preserves archive extraction compatibility", func(t *testing.T) {
		t.Parallel()
		archiveBytes, err := os.ReadFile("testdata/basic.tar.gz")
		if err != nil {
			t.Fatalf("os.ReadFile: %v", err)
		}
		ts := httptest.NewTLSServer(http.HandlerFunc(func(w http.ResponseWriter, r *http.Request) {
			if strings.HasSuffix(r.URL.Path, "/repository/archive.tar.gz") {
				w.WriteHeader(http.StatusOK)
				if _, err := w.Write(archiveBytes); err != nil {
					t.Errorf("write archive: %v", err)
				}
				return
			}
			w.WriteHeader(http.StatusForbidden)
			if _, err := w.Write([]byte(`{"message":"403 Forbidden"}`)); err != nil {
				t.Errorf("write ci lint error: %v", err)
			}
		}))
		t.Cleanup(ts.Close)

		handler := tarballHandler{httpClient: ts.Client()}
		handler.init(
			t.Context(),
			&Repo{host: strings.TrimPrefix(ts.URL, "https://")},
			&gitlab.Project{ID: 42},
			"abc123",
		)
		t.Cleanup(func() {
			if err := handler.cleanup(); err != nil {
				t.Errorf("handler.cleanup: %v", err)
			}
		})

		files, err := handler.listFiles(func(string) (bool, error) { return true, nil })
		if err != nil {
			t.Fatalf("listFiles: %v", err)
		}
		want := []string{"file0", "dir1/file1", "dir1/dir2/file2", "gitlabscorecard_flattened_ci.yaml"}
		if !cmp.Equal(want, files, cmpopts.SortSlices(isSortedString)) {
			t.Fatalf("listFiles mismatch (-want +got):\n%s", cmp.Diff(want, files, cmpopts.SortSlices(isSortedString)))
		}
	})
}
