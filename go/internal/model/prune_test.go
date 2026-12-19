package model

import "testing"

func TestPruneKeepsSourceIntact(t *testing.T) {
	parent := &Tweet{ID: "p"}
	quote := &Tweet{ID: "q"}
	tweet := &Tweet{ID: "m", Parent: parent, Quote: quote}

	noFather := tweet.Prune(View{NoFather: true})
	if noFather.Parent != nil || noFather.Quote != quote {
		t.Fatalf("NoFather view = %#v", noFather)
	}
	noSon := tweet.Prune(View{NoSon: true})
	if noSon.Quote != nil || noSon.Parent != parent {
		t.Fatalf("NoSon view = %#v", noSon)
	}
	both := tweet.Prune(View{NoFather: true, NoSon: true})
	if both.Parent != nil || both.Quote != nil {
		t.Fatalf("both view = %#v", both)
	}
	// The cached tweet must be untouched: pruning shares no mutable state.
	if tweet.Parent != parent || tweet.Quote != quote {
		t.Fatal("Prune mutated the source tweet")
	}
	if tweet.Prune(View{}) != tweet {
		t.Fatal("empty view should return the same tweet")
	}
}
