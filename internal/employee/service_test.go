package employee

import "testing"

func TestValidateMedicalDepartmentCodeAllowsCanonicalClinicalCodes(t *testing.T) {
	codes := []string{
		"general_outpatient", "internal_medicine", "surgery", "orthopedics",
		"gynecology", "obstetrics", "pediatrics", "tcm", "dental",
		"dermatology", "medical_beauty", "ophthalmology", "otolaryngology",
		"physical_exam", "rehabilitation", "emergency",
	}
	for _, code := range codes {
		code := code
		if err := validateMedicalDepartmentCode(&code); err != nil {
			t.Fatalf("expected %q to be accepted, got %v", code, err)
		}
	}
}

func TestValidateMedicalDepartmentCodeRejectsUnknown(t *testing.T) {
	code := "not_a_department"
	if err := validateMedicalDepartmentCode(&code); err == nil {
		t.Fatal("expected unknown department code to be rejected")
	}
}
