package jsonbody

import (
	"bytes"
	"unicode/utf8"
)

// DropNullToolCalls removes `"tool_calls": null` from the messages of a chat
// request and copies every other byte as the client sent it. Some clients send
// the null on every assistant message; OpenAI reads it as "no tool calls", but
// strict gateways (Vercel AI Gateway) refuse the request with "expected array,
// received null". An absent field means the same to every provider, so the
// removal changes nothing for the ones that accepted the null.
//
// Only a member of an object inside the top-level "messages" array is touched,
// and only when its value is the literal null: a non-null tool_calls, the same
// key anywhere else, and a "tool_calls": null written inside a string all pass
// through. changed=false returns raw itself, the common case, and also any body
// this scan does not understand (it is left for the upstream to judge).
func DropNullToolCalls(raw []byte) (out []byte, changed bool) {
	if !bytes.Contains(raw, []byte("null")) || !bytes.Contains(raw, []byte(`tool_calls`)) || !utf8.Valid(raw) {
		return raw, false
	}
	i := skipWS(raw, 0)
	if i >= len(raw) || raw[i] != '{' {
		return raw, false
	}
	var cuts [][2]int
	ok := eachMember(raw, i, func(key string, vs, ve int) bool {
		if key != "messages" || raw[vs] != '[' {
			return true
		}
		return eachElement(raw, vs, func(es, _ int) bool {
			if raw[es] != '{' {
				return true
			}
			type span struct{ ks, ve int }
			var members []span
			null := -1
			if !eachMemberSpan(raw, es, func(key string, ks, vs, ve int) bool {
				if key == "tool_calls" && ve-vs == 4 && string(raw[vs:ve]) == "null" {
					null = len(members)
				}
				members = append(members, span{ks, ve})
				return true
			}) {
				return false
			}
			switch {
			case null < 0:
			case null > 0: // drop from the end of the previous member: its comma goes too
				cuts = append(cuts, [2]int{members[null-1].ve, members[null].ve})
			case len(members) > 1: // the first member: drop up to the next key
				cuts = append(cuts, [2]int{members[0].ks, members[1].ks})
			default: // the only member: {} remains
				cuts = append(cuts, [2]int{members[0].ks, members[0].ve})
			}
			return true
		})
	})
	if !ok || len(cuts) == 0 {
		return raw, false
	}
	var b bytes.Buffer
	b.Grow(len(raw))
	prev := 0
	for _, c := range cuts {
		b.Write(raw[prev:c[0]])
		prev = c[1]
	}
	b.Write(raw[prev:])
	return b.Bytes(), true
}

// eachMember walks the members of the object at raw[i]=='{', calling fn with
// each key and its value span. It reports false on malformed input or when fn
// stops.
func eachMember(raw []byte, i int, fn func(key string, vs, ve int) bool) bool {
	return eachMemberSpan(raw, i, func(key string, _, vs, ve int) bool { return fn(key, vs, ve) })
}

// eachMemberSpan is eachMember with the key's start, for callers that cut
// whole members.
func eachMemberSpan(raw []byte, i int, fn func(key string, ks, vs, ve int) bool) bool {
	i = skipWS(raw, i+1)
	for n := 0; ; n++ {
		if i >= len(raw) {
			return false
		}
		if raw[i] == '}' {
			return true
		}
		if n > 0 {
			if raw[i] != ',' {
				return false
			}
			i = skipWS(raw, i+1)
		}
		if i >= len(raw) || raw[i] != '"' {
			return false
		}
		ks := i
		ke := skipString(raw, i)
		if ke < 0 {
			return false
		}
		key, ok := keyText(raw[ks:ke])
		if !ok {
			return false
		}
		i = skipWS(raw, ke)
		if i >= len(raw) || raw[i] != ':' {
			return false
		}
		vs := skipWS(raw, i+1)
		ve := skipValue(raw, vs)
		if ve < 0 || vs >= len(raw) {
			return false
		}
		if !fn(key, ks, vs, ve) {
			return false
		}
		i = skipWS(raw, ve)
	}
}

// eachElement walks the elements of the array at raw[i]=='['.
func eachElement(raw []byte, i int, fn func(es, ee int) bool) bool {
	i = skipWS(raw, i+1)
	for n := 0; ; n++ {
		if i >= len(raw) {
			return false
		}
		if raw[i] == ']' {
			return true
		}
		if n > 0 {
			if raw[i] != ',' {
				return false
			}
			i = skipWS(raw, i+1)
		}
		ee := skipValue(raw, i)
		if ee < 0 {
			return false
		}
		if !fn(i, ee) {
			return false
		}
		i = skipWS(raw, ee)
	}
}
