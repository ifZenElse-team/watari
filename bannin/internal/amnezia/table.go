package amnezia

import (
	"bytes"
	"encoding/json"
	"errors"
	"fmt"
	"strings"
)

// Table is the Amnezia clients table (the clientsTable file): a JSON array of
// objects {"clientId": <public key>, "userData": {"clientName": …, "creationDate": …, …}}.
// The AmneziaVPN app uses it to show client names.
//
// Entries are kept as is (json.RawMessage): foreign fields and key order are
// never lost. On write the array is formatted the same way the app writes it
// (QJsonDocument::Indented — 4-space indentation).
type Table struct {
	Entries []json.RawMessage
}

// ParseTable parses the table. An empty file is an empty table.
func ParseTable(b []byte) (*Table, error) {
	if len(bytes.TrimSpace(b)) == 0 {
		return &Table{}, nil
	}
	var raw []json.RawMessage
	dec := json.NewDecoder(bytes.NewReader(b))
	if err := dec.Decode(&raw); err != nil {
		return nil, fmt.Errorf("clients table: not a JSON array: %w", err)
	}
	if dec.More() {
		return nil, errors.New("clients table: trailing data after the array")
	}
	for i, r := range raw {
		if len(bytes.TrimSpace(r)) == 0 || bytes.TrimSpace(r)[0] != '{' {
			return nil, fmt.Errorf("clients table: element %d is not an object", i)
		}
	}
	return &Table{Entries: raw}, nil
}

type entryHead struct {
	ClientID string `json:"clientId"`
	UserData struct {
		ClientName   string `json:"clientName"`
		CreationDate string `json:"creationDate"`
	} `json:"userData"`
}

// EntryInfo returns the clientId, name and creation date of an entry.
func EntryInfo(r json.RawMessage) (id, name, created string) {
	var h entryHead
	if json.Unmarshal(r, &h) != nil {
		return "", "", ""
	}
	return h.ClientID, h.UserData.ClientName, h.UserData.CreationDate
}

// NewEntry returns a table entry the way the Amnezia app creates it.
func NewEntry(pub, name, created string) json.RawMessage {
	type userData struct {
		ClientName   string `json:"clientName"`
		CreationDate string `json:"creationDate"`
	}
	type entry struct {
		ClientID string   `json:"clientId"`
		UserData userData `json:"userData"`
	}
	var buf bytes.Buffer
	enc := json.NewEncoder(&buf)
	enc.SetEscapeHTML(false)
	_ = enc.Encode(entry{ClientID: pub, UserData: userData{ClientName: name, CreationDate: created}})
	return json.RawMessage(bytes.TrimSpace(buf.Bytes()))
}

// Bytes returns the table in the app's format: 4-space indentation, trailing newline.
func (t *Table) Bytes() ([]byte, error) {
	var buf bytes.Buffer
	if len(t.Entries) == 0 {
		return []byte("[\n]\n"), nil
	}
	buf.WriteString("[\n")
	for i, e := range t.Entries {
		var compact bytes.Buffer
		if err := json.Compact(&compact, e); err != nil {
			return nil, err
		}
		var ind bytes.Buffer
		if err := json.Indent(&ind, compact.Bytes(), "    ", "    "); err != nil {
			return nil, err
		}
		buf.WriteString("    ")
		buf.Write(ind.Bytes())
		if i < len(t.Entries)-1 {
			buf.WriteString(",")
		}
		buf.WriteString("\n")
	}
	buf.WriteString("]\n")
	return buf.Bytes(), nil
}

// SameForeignEntries reports whether the foreign entries of two tables match in
// order and content (whitespace-insensitive comparison).
func SameForeignEntries(before, after *Table, own func(pub string) bool) bool {
	f := func(t *Table) []string {
		var out []string
		for _, e := range t.Entries {
			id, _, _ := EntryInfo(e)
			if own(id) {
				continue
			}
			var c bytes.Buffer
			if json.Compact(&c, e) != nil {
				out = append(out, strings.TrimSpace(string(e)))
				continue
			}
			out = append(out, c.String())
		}
		return out
	}
	a, b := f(before), f(after)
	if len(a) != len(b) {
		return false
	}
	for i := range a {
		if a[i] != b[i] {
			return false
		}
	}
	return true
}
