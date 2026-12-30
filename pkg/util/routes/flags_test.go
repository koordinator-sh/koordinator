/*
Copyright 2022 The Koordinator Authors.

Licensed under the Apache License, Version 2.0 (the "License");
you may not use this file except in compliance with the License.
You may obtain a copy of the License at

    http://www.apache.org/licenses/LICENSE-2.0

Unless required by applicable law or agreed to in writing, software
distributed under the License is distributed on an "AS IS" BASIS,
WITHOUT WARRANTIES OR CONDITIONS OF ANY KIND, either express or implied.
See the License for the specific language governing permissions and
limitations under the License.
*/

package routes

import (
	"errors"
	"io"
	"net/http"
	"net/http/httptest"
	"strings"
	"testing"

	"github.com/stretchr/testify/assert"
	"k8s.io/apiserver/pkg/server/mux"
)

func resetRegisteredFlags() {
	lock.Lock()
	defer lock.Unlock()
	registeredFlags = map[string]debugFlag{}
}

func TestNewDebugFlagsAndInstall(t *testing.T) {
	resetRegisteredFlags()
	defer resetRegisteredFlags()

	m := mux.NewPathRecorderMux("test")
	f := NewDebugFlags(m)
	assert.NotNil(t, f.c)

	called := false
	f.Install("v", func(w http.ResponseWriter, r *http.Request) {
		called = true
		w.WriteHeader(http.StatusOK)
		_, _ = w.Write([]byte("ok"))
	})

	lock.RLock()
	_, ok := registeredFlags["v"]
	lock.RUnlock()
	assert.True(t, ok)

	req := httptest.NewRequest(http.MethodGet, "/debug/flags/v", nil)
	rr := httptest.NewRecorder()
	m.ServeHTTP(rr, req)
	assert.True(t, called)
	assert.Equal(t, http.StatusOK, rr.Code)
	assert.Equal(t, "ok", rr.Body.String())
}

func TestDebugFlagsIndex(t *testing.T) {
	resetRegisteredFlags()
	defer resetRegisteredFlags()

	m := mux.NewPathRecorderMux("test")
	f := NewDebugFlags(m)
	f.Install("v", func(w http.ResponseWriter, r *http.Request) {})
	f.Install("logtostderr", func(w http.ResponseWriter, r *http.Request) {})

	req := httptest.NewRequest(http.MethodGet, "/debug/flags/", nil)
	rr := httptest.NewRecorder()
	f.Index(rr, req)

	body := rr.Body.String()
	assert.Contains(t, body, "/debug/flags/")
	assert.Contains(t, body, "v")
	assert.Contains(t, body, "logtostderr")
}

func TestStringFlagPutHandler(t *testing.T) {
	t.Run("PUT success", func(t *testing.T) {
		handler := StringFlagPutHandler(func(s string) (string, error) {
			return "set to " + s, nil
		})
		req := httptest.NewRequest(http.MethodPut, "/debug/flags/v", strings.NewReader("2"))
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		assert.Equal(t, http.StatusOK, rr.Code)
		assert.Equal(t, "text/plain", rr.Header().Get("Content-Type"))
		assert.Equal(t, "nosniff", rr.Header().Get("X-Content-Type-Options"))
		assert.Equal(t, "set to 2\n", rr.Body.String())
	})

	t.Run("PUT setter error", func(t *testing.T) {
		handler := StringFlagPutHandler(func(s string) (string, error) {
			return "", errors.New("invalid value")
		})
		req := httptest.NewRequest(http.MethodPut, "/debug/flags/v", strings.NewReader("bad"))
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		assert.Equal(t, http.StatusBadRequest, rr.Code)
		assert.Equal(t, "invalid value\n", rr.Body.String())
	})

	t.Run("unsupported method", func(t *testing.T) {
		handler := StringFlagPutHandler(func(s string) (string, error) {
			return s, nil
		})
		req := httptest.NewRequest(http.MethodGet, "/debug/flags/v", nil)
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		assert.Equal(t, http.StatusNotAcceptable, rr.Code)
		assert.Equal(t, "unsupported http method\n", rr.Body.String())
	})

	t.Run("body read error", func(t *testing.T) {
		handler := StringFlagPutHandler(func(s string) (string, error) {
			return s, nil
		})
		req := httptest.NewRequest(http.MethodPut, "/debug/flags/v", errReader{})
		rr := httptest.NewRecorder()
		handler.ServeHTTP(rr, req)
		assert.Equal(t, http.StatusBadRequest, rr.Code)
		assert.Contains(t, rr.Body.String(), "error reading request body")
	})
}

func TestWritePlainText(t *testing.T) {
	rr := httptest.NewRecorder()
	writePlainText(http.StatusCreated, "hello", rr)
	assert.Equal(t, http.StatusCreated, rr.Code)
	assert.Equal(t, "text/plain", rr.Header().Get("Content-Type"))
	assert.Equal(t, "nosniff", rr.Header().Get("X-Content-Type-Options"))
	assert.Equal(t, "hello\n", rr.Body.String())
}

type errReader struct{}

func (errReader) Read(p []byte) (int, error) {
	return 0, errors.New("read failed")
}

func (errReader) Close() error { return nil }

// ensure errReader satisfies io.ReadCloser used by http.Request.Body
var _ io.ReadCloser = errReader{}
