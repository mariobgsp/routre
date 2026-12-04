package proxy

import (
	"github.com/mariobgsp/routre/internal/proxy/dialect"
	"io"
)

func openAIToGemini(body []byte) ([]byte, error) { return dialect.OpenAIToGemini(body) }
func geminiToOpenAI(body []byte, model string) ([]byte, error) {
	return dialect.GeminiToOpenAI(body, model)
}
func geminiFinishToOpenAI(fr string) string { return dialect.GeminiFinishToOpenAI(fr) }
func translateStream(w io.Writer, upstream io.Reader, from, to apiFormat, flush func()) error {
	return dialect.New().Stream(dialect.Format(from), dialect.Format(to), upstream, w, flush)
}
