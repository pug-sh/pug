package wellknown

import "testing"

func TestEvents(t *testing.T) {
	events := Events()
	added, found := events["add_to_cart"]
	if !found {
		t.Fatalf("no add_to_cart among %d events", len(events))
	}
	if f := added.Fields().ByName("product_id"); f == nil || f.JSONName() != "productId" {
		t.Errorf("product_id of add_to_cart is %v, want a field that SDKs send as productId", f)
	}
	if md, found := events[""]; found {
		t.Errorf("%s has no kind, so it is no event", md.FullName())
	}
}
