package ctc

import (
	"encoding/json"
	"fmt"
	"os"
)

// Vocab maps between CTC token symbols and integer IDs.
type Vocab struct {
	TokenToID map[string]int
	IDToToken []string
	BlankID   int
	UnkID     int
	PadID     int
}

// LoadVocab loads a HuggingFace vocab.json (symbol -> id).
func LoadVocab(path string) (*Vocab, error) {
	raw, err := os.ReadFile(path)
	if err != nil {
		return nil, fmt.Errorf("read vocab: %w", err)
	}
	return ParseVocab(raw)
}

// ParseVocab parses a HuggingFace vocab.json payload.
func ParseVocab(raw []byte) (*Vocab, error) {
	m := make(map[string]int)
	if err := json.Unmarshal(raw, &m); err != nil {
		return nil, fmt.Errorf("parse vocab json: %w", err)
	}
	if len(m) == 0 {
		return nil, fmt.Errorf("empty vocabulary")
	}
	maxID := -1
	for _, id := range m {
		if id < 0 {
			return nil, fmt.Errorf("negative token id %d", id)
		}
		if id > maxID {
			maxID = id
		}
	}
	idToToken := make([]string, maxID+1)
	for tok, id := range m {
		idToToken[id] = tok
	}

	blankID := 0
	if id, ok := m["<blank>"]; ok {
		blankID = id
	} else if id, ok := m["<pad>"]; ok {
		blankID = id
	}
	unkID := -1
	if id, ok := m["<unk>"]; ok {
		unkID = id
	}
	padID := -1
	if id, ok := m["<pad>"]; ok {
		padID = id
	}

	return &Vocab{
		TokenToID: m,
		IDToToken: idToToken,
		BlankID:   blankID,
		UnkID:     unkID,
		PadID:     padID,
	}, nil
}

// Size returns the number of classes in the vocabulary.
func (v *Vocab) Size() int {
	return len(v.IDToToken)
}

// CharID returns the token ID for a single lowercase character, or (-1, false) if absent.
func (v *Vocab) CharID(r rune) (int, bool) {
	id, ok := v.TokenToID[string(r)]
	return id, ok
}

// IsSpecial reports whether id is a non-character special token (blank, pad, eos, unk).
func (v *Vocab) IsSpecial(id int) bool {
	if id < 0 || id >= len(v.IDToToken) {
		return true
	}
	if id == v.BlankID || id == v.UnkID || id == v.PadID {
		return true
	}
	tok := v.IDToToken[id]
	return len(tok) != 1
}

// DefaultMMSVocab returns the exact 31-token vocabulary of onnx-community/mms-300m-1130-forced-aligner-ONNX.
// Useful for unit tests that run without model files on disk.
func DefaultMMSVocab() *Vocab {
	raw := []byte(`{"'":28,"</s>":2,"<blank>":0,"<pad>":1,"<unk>":3,"a":4,"b":20,"c":23,"d":16,"e":6,"f":27,"g":17,"h":18,"i":5,"j":25,"k":14,"l":15,"m":13,"n":7,"o":8,"p":21,"q":29,"r":12,"s":11,"t":10,"u":9,"v":24,"w":22,"x":30,"y":19,"z":26}`)
	v, err := ParseVocab(raw)
	if err != nil {
		panic(err)
	}
	return v
}
