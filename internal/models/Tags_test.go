package models

import "testing"

func TestSanitizeTags(t *testing.T) {
	result, ok := SanitizeTags([]string{" Contract ", "contract", "待续签", "", "  "})
	if !ok {
		t.Fatal("expected sanitisation to succeed")
	}
	if len(result) != 2 {
		t.Fatalf("expected 2 deduplicated tags, got %v", result)
	}
	if result[0] != "contract" || result[1] != "待续签" {
		t.Fatalf("unexpected normalised tags: %v", result)
	}

	tooMany := make([]string, MaxTagsPerFile+1)
	for i := range tooMany {
		tooMany[i] = "tag" + string(rune('a'+i%26)) + string(rune('a'+(i/26)%26))
	}
	_, ok = SanitizeTags(tooMany)
	if ok {
		t.Fatal("expected failure when exceeding MaxTagsPerFile")
	}
}

func TestTagSetContainsAll(t *testing.T) {
	set := TagSet{"contract", "renewal"}
	if !set.ContainsAll(TagSet{"contract"}) {
		t.Error("single tag filter should match")
	}
	if !set.ContainsAll(TagSet{"contract", "renewal"}) {
		t.Error("intersection filter should match")
	}
	if set.ContainsAll(TagSet{"contract", "invoice"}) {
		t.Error("filter containing a missing tag must not match")
	}
	if !set.ContainsAll(TagSet{}) {
		t.Error("empty filter must match every set")
	}
	if !(TagSet{}).ContainsAll(TagSet{}) {
		t.Error("empty filter must match an untagged file")
	}
	if (TagSet{}).ContainsAll(TagSet{"contract"}) {
		t.Error("untagged file must not match a tag filter")
	}
}

func TestTagSetAddRemove(t *testing.T) {
	set := TagSet{"contract"}
	merged, ok := set.Add(TagSet{"renewal", "contract"})
	if !ok {
		t.Fatal("add should succeed")
	}
	if !merged.Equal(TagSet{"contract", "renewal"}) {
		t.Fatalf("unexpected merged set: %v", merged)
	}
	// the original set must not be mutated
	if !set.Equal(TagSet{"contract"}) {
		t.Fatalf("original set was mutated: %v", set)
	}

	removed := merged.Remove(TagSet{"contract"})
	if !removed.Equal(TagSet{"renewal"}) {
		t.Fatalf("unexpected set after removal: %v", removed)
	}
	if !merged.Equal(TagSet{"contract", "renewal"}) {
		t.Fatal("remove must not mutate the receiver")
	}
}

func TestTagSetAddLimit(t *testing.T) {
	set := make(TagSet, MaxTagsPerFile)
	for i := range set {
		set[i] = "tag-" + string(rune('a'+i))
	}
	set, _ = SanitizeTags([]string(set))
	_, ok := set.Add(TagSet{"one-more"})
	if ok {
		t.Fatal("adding beyond MaxTagsPerFile must fail")
	}
}
