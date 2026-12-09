package main

import (
	"bytes"
	"encoding/json"
	"fmt"
	"io"
	"net/http"
	"time"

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
	raw, _ := io.ReadAll(io.LimitReader(res.Body, 20000))
	return res.StatusCode, string(raw)
}

func tokenFor(tenantID int64) string {
	t, _, _ := auth.GenerateToken("044e73af4fffe9171f2e9cc7530723dcbf80a44b9d318180f1ec1d957dd15a18", 1, auth.UserTypeAdmin, &tenantID, 107, 1)
	return t
}

func pollExisting(tok, runID, label string) {
	for i := 0; i < 60; i++ {
		time.Sleep(10 * time.Second)
		c2, b2 := call(tok, "GET", "/api/v1/content-ai/visibility/runs/"+runID, "")
		if c2 != 200 {
			fmt.Printf("poll %s status=%d\n", runID, c2)
			continue
		}
		var probe struct {
			Status string `json:"status"`
		}
		json.Unmarshal([]byte(b2), &probe)
		if probe.Status == "completed" || probe.Status == "failed" || probe.Status == "done" {
			fmt.Printf("===== RESULT %s (%s) =====\n%s\n\n", label, runID, b2)
			return
		}
		if i%6 == 5 {
			fmt.Printf("...polling %s status=%s\n", runID, probe.Status)
		}
	}
}

func main() {
	pollExisting(tokenFor(43), "1", "怀宁·哪里做埋线好")
	pollExisting(tokenFor(43), "2", "怀宁·独秀怎么样")
	type qc struct {
		tenant int64
		q      string
	}
	qs := []qc{
		{43, "怀宁哪里可以做埋线减肥？怀宁县哪家医院埋线做得比较好？"},
		{43, "怀宁独秀中医院怎么样？"},
		{24, "武汉治疗腰腿痛哪家医院比较好？"},
		{24, "武汉中西医结合骨科医院怎么样？"},
	}
	for _, item := range qs[:0] {
		tok := tokenFor(item.tenant)
		c, b := call(tok, "POST", "/api/v1/content-ai/actions/visibility", fmt.Sprintf(`{"question":%q,"region":"%s"}`, item.q, map[int64]string{43: "安徽省安庆市怀宁县", 24: "湖北省武汉市"}[item.tenant]))
		fmt.Printf("===== START tenant%d: %s (status %d) =====\n%s\n", item.tenant, item.q, c, b)
		var start struct {
			RunID any `json:"run_id"`
		}
		json.Unmarshal([]byte(b), &start)
		runID := fmt.Sprint(start.RunID)
		if runID == "" || runID == "<nil>" {
			fmt.Println("NO run_id, skip")
			continue
		}
		// 轮询
		for i := 0; i < 60; i++ {
			time.Sleep(10 * time.Second)
			c2, b2 := call(tok, "GET", "/api/v1/content-ai/visibility/runs/"+runID, "")
			if c2 != 200 {
				continue
			}
			var probe struct {
				Data struct {
					Status string `json:"status"`
				} `json:"data"`
			}
			json.Unmarshal([]byte(b2), &probe)
			if probe.Data.Status == "completed" || probe.Data.Status == "failed" || probe.Data.Status == "done" {
				fmt.Printf("===== RESULT tenant%d: %s =====\n%s\n\n", item.tenant, item.q, b2)
				break
			}
			if i%6 == 5 {
				fmt.Printf("...polling %s status=%s\n", runID, probe.Data.Status)
			}
		}
	}
}
