package handlers

import (
	"net/http"
	"net/http/httptest"
	"testing"
	"testing/fstest"

	"github.com/gin-gonic/gin"
)

func TestStaticPageWithPrefetchDirectory(t *testing.T) {
	static := NewStaticHandler(fstest.MapFS{
		"dist/settings.html":         {Data: []byte("Settings page")},
		"dist/settings/prefetch.txt": {Data: []byte("Prefetch data")},
	})
	request := httptest.NewRequest(http.MethodGet, "/settings", nil)
	recorder := httptest.NewRecorder()
	ctx, _ := gin.CreateTestContext(recorder)
	ctx.Request = request
	if err := static.Serve(ctx); err != nil {
		t.Fatal(err)
	}
	if recorder.Code != http.StatusOK || recorder.Body.String() != "Settings page" {
		t.Fatalf("got status %d and body %q", recorder.Code, recorder.Body.String())
	}
}
