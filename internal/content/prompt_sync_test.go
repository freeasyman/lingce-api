package content

import "testing"

func TestSyncPromptTextReplaceByPeriod(t *testing.T) {
	p := "风格名称：当代人文水墨漫画。主题色：米驼色。画面主体：医生背影。图上文字：旧标题。构图：居中。"
	out := syncPromptText(p, "新标题", "新正文")
	want := "风格名称：当代人文水墨漫画。主题色：米驼色。画面主体：医生背影。图上文字：新标题；新正文。构图：居中。"
	if out != want {
		t.Fatalf("got %q", out)
	}
}

func TestSyncPromptTextReplaceBySemicolon(t *testing.T) {
	p := "画面主体：医生；图上文字：旧字；构图：居中。"
	out := syncPromptText(p, "新标题", "")
	if out != "画面主体：医生；图上文字：新标题；构图：居中。" {
		t.Fatalf("got %q", out)
	}
}

func TestSyncPromptTextAppend(t *testing.T) {
	p := "画面主体：医生背影。构图：居中。"
	out := syncPromptText(p, "新标题", "新正文")
	if out != "画面主体：医生背影。构图：居中。图上文字：新标题；新正文" {
		t.Fatalf("got %q", out)
	}
}

func TestSyncPromptTextEmptyPrompt(t *testing.T) {
	if out := syncPromptText("", "标题", "正文"); out != "图上文字：标题；正文" {
		t.Fatalf("got %q", out)
	}
}

func TestSyncPromptTextEmptyFields(t *testing.T) {
	if out := syncPromptText("风格：水墨。", "", " "); out != "风格：水墨。" {
		t.Fatalf("got %q", out)
	}
}

func TestDraftCardFields(t *testing.T) {
	raw := `{"title":"t","cards":[{"card_title":"A","body":"B","ratio":"3:4","image_prompt":"p1"},{"card_title":"C","body":"D","ratio":"3:4","image_prompt":"p2"}]}`
	ti, bd := draftCardFields(raw, 1)
	if ti != "C" || bd != "D" {
		t.Fatalf("got %q %q", ti, bd)
	}
	if ti, bd = draftCardFields("not-json", 0); ti != "" || bd != "" {
		t.Fatalf("want empty, got %q %q", ti, bd)
	}
}
