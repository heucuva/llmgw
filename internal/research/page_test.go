package research

import (
	"testing"
)

func extractResearchPage(contentType string, data []byte, limit int) (*Page, error) {
	var page Page
	if err := page.Extract(contentType, data, limit); err != nil {
		return nil, err
	}

	return &page, nil
}

func TestResearchText(t *testing.T) {
	const page = `<head><title>hidden</title></head><main>Read &amp; <b>check</b><script>hidden</script>
		<style>hidden</style><p hidden>hidden</p><aside aria-hidden="true">hidden</aside>
		<a href="https://example.org/hidden">facts</a><template>hidden</template></main>`
	result, err := extractResearchPage("text/html; charset=UTF-8", []byte(page), len(page))
	if err != nil || result.Text != "Read & check facts" || result.ContentType != "text/html" || result.Truncated {
		t.Fatal("unexpected HTML extraction", result, err)
	}

	result, err = extractResearchPage("text/plain", []byte("ab\u20ac"), 4)
	if err != nil || result.Text != "ab" || !result.Truncated {
		t.Fatal("incorrect UTF-8 truncation", result, err)
	}

	for kind, data := range map[string]string{
		"application/json": "{}", "text/plain; charset=latin1": "test", "text/html": "<script>empty</script>",
		"text/plain": "\xff", "text/plain; charset=utf-8": "x\x00y", "": "missing type",
	} {
		if page, err := extractResearchPage(kind, []byte(data), 16); err == nil || page != nil {
			t.Fatal("accepted unsupported page", kind)
		}
	}
}
