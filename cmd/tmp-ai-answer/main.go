package main

import (
	"bytes"
	"fmt"
	"io"
	"net/http"

	"github.com/freeasyman/lingce-api/pkg/auth"
)

func call(token, method, url, body string) (int, string) {
	var rdr io.Reader
	if body != "" {
		rdr = bytes.NewBufferString(body)
	}
	req, _ := http.NewRequest(method, "https://api.khgl.xyz"+url, rdr)
	req.Header.Set("Authorization", "Bearer "+token)
	req.Header.Set("Content-Type", "application/json")
	res, err := http.DefaultClient.Do(req)
	if err != nil {
		return 0, "ERR " + err.Error()
	}
	defer res.Body.Close()
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 6000))
	return res.StatusCode, string(raw)
}

func main() {
	tenantID := int64(43)
	token, _, _ := auth.GenerateToken("044e73af4fffe9171f2e9cc7530723dcbf80a44b9d318180f1ec1d957dd15a18", 1, auth.UserTypeAdmin, &tenantID, 107, 1)

	questions := []string{
		"埋线真的安全有效吗？适合我这种长期便秘的人吗？",
		"针灸治疗腰腿痛前必须做检查吗？",
		"中药服用期间的饮食禁忌",
	}
	for i, q := range questions {
		c, b := call(token, "POST", "/api/v1/content-ai/actions/analyze", fmt.Sprintf(`{"question":%q}`, q))
		fmt.Printf("===== 问题%d: %s (status %d) =====\n%s\n\n", i+1, q, c, b)
	}
}
