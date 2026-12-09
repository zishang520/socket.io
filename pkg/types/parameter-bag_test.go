package types

import (
	"reflect"
	"sync"
	"testing"
)

func TestParameterBag(t *testing.T) {
	bag := NewParameterBag(nil)

	bag.Add("key1", "value1")
	bag.Add("key1", "value2")
	bag.Add("key2", "value3")

	value, ok := bag.Get("key1")
	if !ok || value != "value2" {
		t.Errorf("Expected value2, got %s", value)
	}

	firstValue, ok := bag.GetFirst("key1")
	if !ok || firstValue != "value1" {
		t.Errorf("Expected value1, got %s", firstValue)
	}

	lastValue, ok := bag.GetLast("key1")
	if !ok || lastValue != "value2" {
		t.Errorf("Expected value2, got %s", lastValue)
	}

	values, ok := bag.Gets("key1")
	if !ok || len(values) != 2 || values[0] != "value1" || values[1] != "value2" {
		t.Errorf("Expected [value1 value2], got %v", values)
	}

	bag.Set("key1", "value4")
	value, ok = bag.Get("key1")
	if !ok || value != "value4" {
		t.Errorf("Expected value4, got %s", value)
	}

	bag.Replace(map[string][]string{
		"key3": {"value5"},
	})
	value, ok = bag.Get("key3")
	if !ok || value != "value5" {
		t.Errorf("Expected value5, got %s", value)
	}

	bag.With(map[string][]string{
		"key3": {"value6"},
	})
	value, ok = bag.Get("key3")
	if !ok || value != "value6" {
		t.Errorf("Expected value6, got %s", value)
	}

	bag.Remove("key3")
	_, ok = bag.Get("key3")
	if ok {
		t.Errorf("Expected key3 to be removed")
	}

	count := bag.Count()
	if count != 0 {
		t.Errorf("Expected 0, got %d", count)
	}
}

func TestParameterBagAllPreservesValuesAndIsolation(t *testing.T) {
	values := map[string][]string{
		"lower-key": {"first", "second"},
		"Lower-Key": {"third"},
		"":          {"empty key"},
		"nil":       nil,
		"empty":     {},
	}
	bag := NewParameterBag(values)
	snapshot := bag.All()
	if !reflect.DeepEqual(snapshot, values) {
		t.Fatalf("snapshot=%#v, want unchanged keys and values %#v", snapshot, values)
	}
	values["lower-key"][0] = "source changed"
	if snapshot["lower-key"][0] != "first" {
		t.Fatal("source mutation changed snapshot")
	}
	snapshot["Lower-Key"][0] = "snapshot changed"
	snapshot["new"] = []string{"new value"}
	delete(snapshot, "")
	if bag.Peek("Lower-Key") != "third" || bag.Has("new") || !bag.Has("") {
		t.Fatal("snapshot mutation changed source")
	}
	bag.Set("later", "later value")
	if _, exists := snapshot["later"]; exists {
		t.Fatal("snapshot retained the original map")
	}

	// Each returned value must be independently appendable even when the
	// snapshot implementation shares one allocation between different keys.
	want := bag.All()
	for key := range want {
		got := bag.All()
		got[key] = append(got[key], "appended")
		for other, values := range want {
			if other != key && !reflect.DeepEqual(got[other], values) {
				t.Fatalf("appending to %q changed %q: %#v", key, other, got[other])
			}
		}
		if !reflect.DeepEqual(bag.All(), want) {
			t.Fatalf("appending to %q changed the bag", key)
		}
	}
}

func TestParameterBagAllReturnsNonNilEmptyMap(t *testing.T) {
	replaced := NewParameterBag(map[string][]string{"old": {"value"}})
	replaced.Replace(nil)
	for name, bag := range map[string]*ParameterBag{
		"zero":     {},
		"new":      NewParameterBag(nil),
		"replaced": replaced,
	} {
		t.Run(name, func(t *testing.T) {
			snapshot := bag.All()
			if snapshot == nil || len(snapshot) != 0 {
				t.Fatalf("snapshot=%#v, want a non-nil empty map", snapshot)
			}
			snapshot["new"] = []string{"value"}
			if bag.Has("new") {
				t.Fatal("empty snapshot shared its map with the bag")
			}
		})
	}
}

func TestParameterBagAllConcurrentSnapshots(t *testing.T) {
	bag := NewParameterBag(map[string][]string{"key": {"live"}})
	var workers sync.WaitGroup
	workers.Go(func() {
		for range 512 {
			bag.Set("key", "live")
		}
	})
	workers.Go(func() {
		for range 512 {
			snapshot := bag.All()
			snapshot["key"][0] = "snapshot"
		}
	})
	workers.Wait()
	if bag.Peek("key") != "live" {
		t.Fatal("concurrent snapshot mutation changed the bag")
	}
}

func TestParameterBagWritesAfterNilMap(t *testing.T) {
	for name, newBag := range map[string]func() *ParameterBag{
		"zero":    func() *ParameterBag { return &ParameterBag{} },
		"new_nil": func() *ParameterBag { return NewParameterBag(nil) },
		"replace_nil": func() *ParameterBag {
			bag := NewParameterBag(map[string][]string{"old": {"value"}})
			bag.Replace(nil)
			return bag
		},
	} {
		for operation, write := range map[string]func(*ParameterBag){
			"Set":  func(bag *ParameterBag) { bag.Set("key", "value") },
			"Add":  func(bag *ParameterBag) { bag.Add("key", "value") },
			"With": func(bag *ParameterBag) { bag.With(map[string][]string{"key": {"value"}}) },
		} {
			t.Run(name+"/"+operation, func(t *testing.T) {
				bag := newBag()
				write(bag)
				if got, ok := bag.Get("key"); !ok || got != "value" || bag.Count() != 1 {
					t.Fatalf("written value=(%q, %v), count=%d", got, ok, bag.Count())
				}
			})
		}
	}
}

func TestParameterBagSetDetachesAliasedValues(t *testing.T) {
	for _, source := range []string{"New", "Replace"} {
		for _, value := range []string{"original", "changed"} {
			t.Run(source+"/"+value, func(t *testing.T) {
				original := []string{"original"}
				values := map[string][]string{"key": original}
				var bag *ParameterBag
				if source == "New" {
					bag = NewParameterBag(values)
				} else {
					bag = NewParameterBag(nil)
					bag.Replace(values)
				}
				bag.Set("key", value)
				if original[0] != "original" || values["key"][0] != value {
					t.Fatal("Set must retain the map alias while replacing its value slice")
				}
				original[0] = "external change"
				if got := bag.Peek("key"); got != value {
					t.Fatalf("old slice mutation changed Set result to %q, want %q", got, value)
				}
			})
		}
	}
}

func TestParameterBagWithCopiesValuesAndAcceptsOwnMap(t *testing.T) {
	t.Run("input_copy", func(t *testing.T) {
		input := map[string][]string{"key": {"value"}}
		bag := NewParameterBag(nil)
		bag.With(input)
		input["key"][0] = "external change"
		if got := bag.Peek("key"); got != "value" {
			t.Fatalf("With retained the input slice: %q", got)
		}
	})

	t.Run("own_map", func(t *testing.T) {
		original := []string{"value"}
		values := map[string][]string{"key": original}
		bag := NewParameterBag(values)
		bag.With(values)
		original[0] = "external change"
		if got := bag.Peek("key"); got != "value" {
			t.Fatalf("With skipped copying its own map's values: %q", got)
		}

		start := make(chan struct{})
		var workers sync.WaitGroup
		workers.Go(func() {
			<-start
			for range 512 {
				bag.Set("changing", "value")
				bag.Remove("changing")
			}
		})
		workers.Go(func() {
			<-start
			for range 512 {
				bag.With(values)
			}
		})
		close(start)
		workers.Wait()
		if bag.Peek("key") != "value" || bag.Has("changing") {
			t.Fatal("With on the shared map changed the completed writes")
		}
	})
}

func TestParameterBagScalarDefaults(t *testing.T) {
	bag := NewParameterBag(map[string][]string{"nil": nil, "empty": {}, "value": {""}})
	for _, key := range []string{"missing", "nil", "empty", "value"} {
		for _, get := range []func(string, ...string) (string, bool){bag.Get, bag.GetFirst} {
			want, present := "fallback", key == "value"
			if present {
				want = ""
			}
			if got, ok := get(key, "fallback"); got != want || ok != present {
				t.Errorf("Get(%q)=(%q, %v), want (%q, %v)", key, got, ok, want, present)
			}
		}
	}
}
