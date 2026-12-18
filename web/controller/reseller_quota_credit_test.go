package controller

import "testing"

// This request validation runs before any quota lookup or ledger mutation.\nfunc TestQuotaCreditRenewalFormValidation(t *testing.T) {
	valid := quotaCreditRenewalForm{
		OperationKey: "renewal:manager:reseller:001",
		SourceQuotaID: 1, DestinationQuotaID: 2, SourceCreditLotID: 3, AmountBytes: 1024,
	}
	if err := valid.validate(); err != nil {
		t.Fatalf("valid renewal rejected: %v", err)
	}

	tests := []struct {
		name string
		mutate func(*quotaCreditRenewalForm)
	}{
		{name: "missing operation key", mutate: func(f *quotaCreditRenewalForm) { f.OperationKey = "  " }},
		{name: "missing source quota", mutate: func(f *quotaCreditRenewalForm) { f.SourceQuotaID = 0 }},
		{name: "missing destination quota", mutate: func(f *quotaCreditRenewalForm) { f.DestinationQuotaID = 0 }},
		{name: "same source and destination", mutate: func(f *quotaCreditRenewalForm) { f.DestinationQuotaID = f.SourceQuotaID }},
		{name: "missing source lot", mutate: func(f *quotaCreditRenewalForm) { f.SourceCreditLotID = 0 }},
		{name: "zero amount", mutate: func(f *quotaCreditRenewalForm) { f.AmountBytes = 0 }},
		{name: "negative amount", mutate: func(f *quotaCreditRenewalForm) { f.AmountBytes = -1 }},
	}
	for _, tc := range tests {
		t.Run(tc.name, func(t *testing.T) {
			form := valid
			tc.mutate(&form)
			if err := form.validate(); err == nil {
				t.Fatal("invalid renewal form accepted")
			}
		})
	}
}
