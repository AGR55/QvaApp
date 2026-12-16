package handoff

import "testing"

func TestClassifyChecks(t *testing.T) {
	cases := []struct {
		codes []string
		want  Reason
		ok    bool
	}{
		{[]string{"fiat_capital"}, ReasonFiatInsufficient, true},
		{[]string{"qusd_capital"}, ReasonFiatInsufficient, true},
		{[]string{"operation_amount", "fiat_capital"}, ReasonFiatInsufficient, true},
		{[]string{"daily_volume"}, ReasonLimitExceeded, true},
		{[]string{"price_policy"}, ReasonLimitExceeded, true},
		{[]string{"emergency_stop", "quote_age"}, "", false},
	}
	for _, tc := range cases {
		got, ok := ClassifyChecks(tc.codes)
		if got != tc.want || ok != tc.ok {
			t.Fatalf("ClassifyChecks(%v) = %q/%v, quiero %q/%v", tc.codes, got, ok, tc.want, tc.ok)
		}
	}
}

func TestClassifyText(t *testing.T) {
	cases := []struct {
		text string
		want Reason
		ok   bool
	}{
		{"El capital fiat disponible no cubre la operación.", ReasonFiatInsufficient, true},
		{"sin fondos fiat suficientes para cubrir la comisión", ReasonFiatInsufficient, true},
		{"La operación supera el máximo QUSD permitido.", ReasonLimitExceeded, true},
		{"el importe disponible (0.14 QUSD) queda por debajo del mínimo del mercado (5 QUSD)", ReasonLimitExceeded, true},
		{"Oferta bloqueada: requisitos de la contraparte no cumplidos", "", false},
		{"Cacería pausada, mercado desactivado o cotización vencida", "", false},
	}
	for _, tc := range cases {
		got, ok := ClassifyText(tc.text)
		if got != tc.want || ok != tc.ok {
			t.Fatalf("ClassifyText(%q) = %q/%v, quiero %q/%v", tc.text, got, ok, tc.want, tc.ok)
		}
	}
}

func TestSupportedMarketAndNotifyEligible(t *testing.T) {
	if !SupportedMarket("bank_cup") || SupportedMarket("CLASICA") || SupportedMarket("ETECSA") {
		t.Fatal("solo BANK_CUP debe estar soportado por Magda")
	}
	if NotifyEligible("BANK_CUP", ReasonLimitExceeded) != true {
		t.Fatal("un límite operativo en BANK_CUP debe avisarse")
	}
	if NotifyEligible("BANK_CUP", ReasonFiatInsufficient) != false {
		t.Fatal("un bloqueo por capital no debe avisarse")
	}
	if NotifyEligible("CLASICA", ReasonLimitExceeded) != false {
		t.Fatal("un mercado no soportado por Magda no debe avisarse")
	}
}
