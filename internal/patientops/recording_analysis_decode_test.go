package patientops

import "testing"

func TestDecodeScreenshotAnalysisPayloadNormalizesScalarArrays(t *testing.T) {
	payload := []byte(`{
		"conversation_summary":"患者询问术后恢复",
		"patient_question":["术后会疼吗？","多久能恢复？"],
		"concern":["怕疼","担心恢复时间"],
		"decision_maker":[],
		"patient_utterances":["术后会疼吗？"]
	}`)
	analysis, err := decodeScreenshotAnalysisPayload(payload)
	if err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	if analysis.PatientQuestion != "术后会疼吗？；多久能恢复？" {
		t.Fatalf("patient_question = %q", analysis.PatientQuestion)
	}
	if analysis.Concern != "怕疼；担心恢复时间" {
		t.Fatalf("concern = %q", analysis.Concern)
	}
	if analysis.DecisionMaker != "" {
		t.Fatalf("decision_maker = %q, want empty", analysis.DecisionMaker)
	}
}

func TestDecodeScreenshotAnalysisPayloadKeepsStrings(t *testing.T) {
	payload := []byte(`{"patient_question":"术后会疼吗？","concern":"怕疼"}`)
	analysis, err := decodeScreenshotAnalysisPayload(payload)
	if err != nil {
		t.Fatalf("decode payload: %v", err)
	}
	if analysis.PatientQuestion != "术后会疼吗？" || analysis.Concern != "怕疼" {
		t.Fatalf("unexpected values: %#v", analysis)
	}
}
