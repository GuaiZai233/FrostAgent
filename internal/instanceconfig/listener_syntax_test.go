package instanceconfig

import "testing"

func TestValidateListenersMatchesBindableSyntax(t *testing.T) {
	const adapter = "127.0.0.1:11023"
	for _, address := range []string{"127.0.0.1:18080", ":18080", "[::1]:18080", "[fe80::1%eth0]:18080", "localhost:18080", "frostagent.internal:http"} {
		if err := ValidateListeners(address, adapter); err != nil {
			t.Errorf("%q rejected: %v", address, err)
		}
	}
	for _, address := range []string{"invalid-listener", "[::1::2]:18080", "300.1.1.1:18080", "bad_host:18080", "-host:18080", "127.0.0.1:not-a-port", "[::1]"} {
		if err := ValidateListeners(address, adapter); err == nil {
			t.Errorf("%q accepted", address)
		}
	}
}
