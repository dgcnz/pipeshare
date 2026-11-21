package spec

import (
	"bytes"
	"encoding/json"
	"fmt"
)

// ReplaceStream returns the spec with stream id old replaced by repl in every
// panel's "streams" (keeping it once if both were listed). Everything else,
// including key order, is kept. changed is false if no panel listed old.
func ReplaceStream(raw []byte, old, repl string) (out []byte, changed bool, err error) {
	top, err := orderedObject(raw)
	if err != nil {
		return nil, false, err
	}
	for i := range top {
		if top[i].key != "panels" {
			continue
		}
		var panels []json.RawMessage
		if err := json.Unmarshal(top[i].val, &panels); err != nil {
			return nil, false, err
		}
		for j, praw := range panels {
			p, err := orderedObject(praw)
			if err != nil {
				return nil, false, err
			}
			for k := range p {
				if p[k].key != "streams" {
					continue
				}
				var ids []string
				if err := json.Unmarshal(p[k].val, &ids); err != nil {
					return nil, false, err
				}
				var next []string
				hit := false
				for _, id := range ids {
					if id == old {
						id, hit = repl, true
					}
					if !contains(next, id) {
						next = append(next, id)
					}
				}
				if hit {
					p[k].val, _ = json.Marshal(next)
					panels[j] = p.marshal()
					changed = true
				}
			}
		}
		top[i].val, _ = json.Marshal(panels)
	}
	if !changed {
		return raw, false, nil
	}
	var b bytes.Buffer
	if err := json.Indent(&b, top.marshal(), "", "  "); err != nil {
		return nil, false, err
	}
	return b.Bytes(), true, nil
}

type kv struct {
	key string
	val json.RawMessage
}

type object []kv

// orderedObject decodes a JSON object keeping its key order.
func orderedObject(raw []byte) (object, error) {
	dec := json.NewDecoder(bytes.NewReader(raw))
	if t, err := dec.Token(); err != nil || t != json.Delim('{') {
		return nil, fmt.Errorf("expected a JSON object")
	}
	var o object
	for dec.More() {
		t, err := dec.Token()
		if err != nil {
			return nil, err
		}
		var v json.RawMessage
		if err := dec.Decode(&v); err != nil {
			return nil, err
		}
		o = append(o, kv{t.(string), v})
	}
	return o, nil
}

func (o object) marshal() []byte {
	var b bytes.Buffer
	b.WriteByte('{')
	for i, e := range o {
		if i > 0 {
			b.WriteByte(',')
		}
		k, _ := json.Marshal(e.key)
		b.Write(k)
		b.WriteByte(':')
		json.Compact(&b, e.val)
	}
	b.WriteByte('}')
	return b.Bytes()
}

// RemoveKey returns the object without its top-level key (other keys keep
// their order). changed is false if the key was absent.
func RemoveKey(raw []byte, key string) ([]byte, bool, error) {
	o, err := orderedObject(raw)
	if err != nil {
		return nil, false, err
	}
	var out object
	for _, e := range o {
		if e.key != key {
			out = append(out, e)
		}
	}
	if len(out) == len(o) {
		return raw, false, nil
	}
	var b bytes.Buffer
	if err := json.Indent(&b, out.marshal(), "", "  "); err != nil {
		return nil, false, err
	}
	return b.Bytes(), true, nil
}
