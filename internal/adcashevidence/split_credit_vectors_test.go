package adcashevidence

import (
	"encoding/json"
	"os"
	"testing"
)

func TestSplitCreditCanonicalEvidenceMatchesIndependentVectors(t *testing.T) {
	raw, err := os.ReadFile("testdata/split_credit_vectors.json")
	if err != nil {
		t.Fatal(err)
	}
	var data struct {
		Vectors []struct {
			Name         string                        `json:"name"`
			Publisher    SplitRemittanceClaims         `json:"publisher_claims"`
			PublisherSHA string                        `json:"publisher_sha256"`
			Account      SplitCreditConfirmationClaims `json:"account_claims"`
			AccountSHA   string                        `json:"account_sha256"`
		} `json:"vectors"`
	}
	if err = json.Unmarshal(raw, &data); err != nil {
		t.Fatal(err)
	}
	if len(data.Vectors) != 3 {
		t.Fatal("independent vector inventory", len(data.Vectors))
	}
	for _, v := range data.Vectors {
		t.Run(v.Name, func(t *testing.T) {
			got, err := SplitRemittanceFingerprint(v.Publisher)
			if err != nil || got != v.PublisherSHA {
				t.Fatal("publisher canonical evidence differs from Python vector", got, v.PublisherSHA, err)
			}
			got, err = SplitCreditConfirmationFingerprint(v.Account)
			if err != nil || got != v.AccountSHA {
				t.Fatal("account canonical evidence differs from Python vector", got, v.AccountSHA, err)
			}
			for i, j := 0, len(v.Publisher.Transfers)-1; i < j; i, j = i+1, j-1 {
				v.Publisher.Transfers[i], v.Publisher.Transfers[j] = v.Publisher.Transfers[j], v.Publisher.Transfers[i]
			}
			for i, j := 0, len(v.Publisher.Deductions)-1; i < j; i, j = i+1, j-1 {
				v.Publisher.Deductions[i], v.Publisher.Deductions[j] = v.Publisher.Deductions[j], v.Publisher.Deductions[i]
			}
			for i, j := 0, len(v.Account.Credits)-1; i < j; i, j = i+1, j-1 {
				v.Account.Credits[i], v.Account.Credits[j] = v.Account.Credits[j], v.Account.Credits[i]
			}
			got, err = SplitRemittanceFingerprint(v.Publisher)
			if err != nil || got != v.PublisherSHA {
				t.Fatal("publisher order changed canonical identity", got, err)
			}
			got, err = SplitCreditConfirmationFingerprint(v.Account)
			if err != nil || got != v.AccountSHA {
				t.Fatal("credit order changed canonical identity", got, err)
			}
		})
	}
}
