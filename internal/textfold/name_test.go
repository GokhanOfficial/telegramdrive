package textfold

import "testing"

func TestFoldName(t *testing.T) {
	for in, want := range map[string]string{
		"İIıiI\u0307": "iiiii", "ŞĞÜÖÇ": "şğüöç", "Invoice.PDF": "invoice.pdf",
		"ÄÉЯБЛОКОΩ": "äéяблокоω", "IĞDIR": "iğdir",
	} {
		if got := FoldName(in); got != want {
			t.Errorf("FoldName(%q) = %q, want %q", in, got, want)
		}
	}
}
