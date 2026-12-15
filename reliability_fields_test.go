package main

import (
	"os"
	"reflect"
	"regexp"
	"strings"
	"testing"
)

// The history chart reads fields of each group by name. A wrong name is
// undefined in the browser, not an error.
func TestReliabilityPageReadsOnlySentGroupFields(t *testing.T) {
	sent := map[string]bool{}
	typ := reflect.TypeOf(reliabilityGroup{})
	for i := 0; i < typ.NumField(); i++ {
		sent[strings.Split(typ.Field(i).Tag.Get("json"), ",")[0]] = true
	}
	page, err := os.ReadFile("index.html")
	if err != nil {
		t.Fatal(err)
	}
	reads := regexp.MustCompile(`G\.map\(g=>g\.(\w+)\)`).FindAllStringSubmatch(string(page), -1)
	if len(reads) == 0 {
		t.Fatal("no group field reads found")
	}
	for _, m := range reads {
		if !sent[m[1]] {
			t.Errorf("page reads g.%s, which the server does not send", m[1])
		}
	}
}
