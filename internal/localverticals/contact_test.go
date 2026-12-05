package localverticals

import "testing"

func TestMarketplaceContactsCannotSupplyExternalLinksOrDialerCommands(t *testing.T) {
	for _, value := range []string{"javascript:12345678", "https://wa.me/12345678", "+919876543210?text=hi", "+919876543210;ext=1", "*12345678#", "+919876543210\n123"} {
		if validMarketplaceContact(value, false) {
			t.Fatalf("unsafe contact accepted: %q", value)
		}
	}
	if !validMarketplaceContact("+91 (98765) 43210", true) {
		t.Fatal("international formatted WhatsApp contact rejected")
	}
	if validMarketplaceContact("9876543210", true) {
		t.Fatal("WhatsApp silently invented international country code")
	}
	if !validMarketplaceContact("9876543210", false) {
		t.Fatal("phone-only contact rejected")
	}
}
