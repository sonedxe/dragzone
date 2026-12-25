package proto

import (
	"bytes"
	"encoding/binary"
	"errors"
	"io"
	"strings"
	"testing"
)

func validOffer() *Control {
	c := NewControl(TypeOffer)
	c.TransferID = strings.Repeat("ab", 16)
	c.FileName = "report.pdf"
	c.Size = 1234
	c.SHA256 = strings.Repeat("cd", 32)
	return c
}

func TestControlValidateKnownGood(t *testing.T) {
	offer := validOffer()
	if err := offer.Validate(); err != nil {
		t.Fatalf("offer invalid: %v", err)
	}
	hello := NewControl(TypeHello)
	hello.DeviceID = strings.Repeat("ef", 16)
	hello.Name = "Mina's MacBook"
	hello.Platform = "macos"
	hello.AppVersion = "0.1.0"
	hello.Features = []string{FeatureResume, FeaturePair}
	if err := hello.Validate(); err != nil {
		t.Fatalf("hello invalid: %v", err)
	}
	acc := NewControl(TypeAccept)
	acc.TransferID = offer.TransferID
	acc.Offset = 512
	if err := acc.Validate(); err != nil {
		t.Fatalf("accept invalid: %v", err)
	}
	rej := NewControl(TypeReject)
	rej.TransferID = offer.TransferID
	rej.Reason = RejectDeclined
	if err := rej.Validate(); err != nil {
		t.Fatalf("reject invalid: %v", err)
	}
	ack := NewControl(TypeAck)
	ack.TransferID = offer.TransferID
	ack.Received = 1024
	if err := ack.Validate(); err != nil {
		t.Fatalf("ack invalid: %v", err)
	}
	end := NewControl(TypeEnd)
	end.TransferID = offer.TransferID
	end.Size = offer.Size
	end.SHA256 = offer.SHA256
	if err := end.Validate(); err != nil {
		t.Fatalf("end invalid: %v", err)
	}
	comp := NewControl(TypeComplete)
	comp.TransferID = offer.TransferID
	comp.SavedName = "report (1).pdf"
	if err := comp.Validate(); err != nil {
		t.Fatalf("complete invalid: %v", err)
	}
	cancel := NewControl(TypeCancel)
	cancel.TransferID = offer.TransferID
	cancel.Reason = CancelUser
	if err := cancel.Validate(); err != nil {
		t.Fatalf("cancel invalid: %v", err)
	}
	ping := NewControl(TypePing)
	ping.Nonce = "0123456789abcdef"
	if err := ping.Validate(); err != nil {
		t.Fatalf("ping invalid: %v", err)
	}
	pair := NewControl(TypePairOK)
	pair.Code = "123 456"
	if err := pair.Validate(); err != nil {
		t.Fatalf("pair_confirm invalid: %v", err)
	}
	res := NewControl(TypePairResult)
	res.Approved = true
	if err := res.Validate(); err != nil {
		t.Fatalf("pair_result invalid: %v", err)
	}
	res2 := NewControl(TypePairResult)
	res2.Approved = false
	res2.Reason = "declined"
	if err := res2.Validate(); err != nil {
		t.Fatalf("pair_result declined invalid: %v", err)
	}
}

func TestControlValidateRejectsBad(t *testing.T) {
	mut := func(fn func(c *Control)) *Control {
		c := validOffer()
		fn(c)
		return c
	}
	bad := []*Control{
		mut(func(c *Control) { c.V = 2 }),
		mut(func(c *Control) { c.T = "bogus" }),
		mut(func(c *Control) { c.TransferID = "short" }),
		mut(func(c *Control) { c.TransferID = strings.Repeat("AB", 16) }), // uppercase not allowed
		mut(func(c *Control) { c.FileName = "../evil.txt" }),
		mut(func(c *Control) { c.FileName = "" }),
		mut(func(c *Control) { c.FileName = strings.Repeat("x", 256) }),
		mut(func(c *Control) { c.Size = -1 }),
		mut(func(c *Control) { c.Size = MaxTransferSize + 1 }),
		mut(func(c *Control) { c.SHA256 = "zz" }),
		mut(func(c *Control) { c.SHA256 = strings.Repeat("A", 64) }),
	}
	if err := bad[0].Validate(); !errors.Is(err, ErrUnsupportedVersion) {
		t.Fatalf("version error = %v, want ErrUnsupportedVersion", err)
	}
	for i, c := range bad[1:] {
		if err := c.Validate(); err == nil {
			t.Errorf("case %d accepted invalid control: %+v", i+1, c)
		}
	}
	// Reject with unknown reason, cancel with bogus reason, complete with slash.
	for _, c := range []*Control{
		{TransferID: validOffer().TransferID, V: 1, T: TypeReject, Reason: "whatever"},
		{TransferID: validOffer().TransferID, V: 1, T: TypeCancel, Reason: "whatever"},
		{TransferID: validOffer().TransferID, V: 1, T: TypeComplete, SavedName: "a/b"},
		{TransferID: validOffer().TransferID, V: 1, T: TypeAccept, Offset: -5},
		{V: 1, T: TypeEnd, TransferID: validOffer().TransferID},
		{V: 1, T: TypeHello, DeviceID: "xyz", Name: "x"},
		{V: 1, T: TypePairOK, Code: "12 34"},
		{V: 1, T: TypePairResult, Approved: false},
		{V: 1, T: TypeError, Code: "nope"},
		{V: 1, T: TypePing},
	} {
		if err := c.Validate(); err == nil {
			t.Errorf("accepted invalid %s: %+v", c.T, c)
		}
	}
}

func TestFrameRoundTrip(t *testing.T) {
	var buf bytes.Buffer
	w := NewWriter(&buf)

	offer := validOffer()
	if err := w.WriteControl(offer); err != nil {
		t.Fatalf("WriteControl: %v", err)
	}
	var id [16]byte
	for i := range id {
		id[i] = byte(i)
	}
	data := bytes.Repeat([]byte("payload!"), 100)
	if err := w.WriteData(id, 4242, data); err != nil {
		t.Fatalf("WriteData: %v", err)
	}

	typ, payload, err := ReadFrame(&buf)
	if err != nil || typ != FrameControl {
		t.Fatalf("ReadFrame control: typ=%d err=%v", typ, err)
	}
	got, err := DecodeControl(payload)
	if err != nil {
		t.Fatalf("DecodeControl: %v", err)
	}
	if got.T != TypeOffer || got.TransferID != offer.TransferID || got.FileName != offer.FileName || got.Size != offer.Size {
		t.Fatalf("decoded control mismatch: %+v", got)
	}

	typ, payload, err = ReadFrame(&buf)
	if err != nil || typ != FrameData {
		t.Fatalf("ReadFrame data: typ=%d err=%v", typ, err)
	}
	gotID, off, gotData, err := ParseDataFrame(payload)
	if err != nil || gotID != id || off != 4242 || !bytes.Equal(gotData, data) {
		t.Fatalf("ParseDataFrame mismatch: id=%x off=%d len=%d err=%v", gotID, off, len(gotData), err)
	}

	// Buffer must be exhausted.
	if _, _, err := ReadFrame(&buf); err != io.EOF {
		t.Fatalf("expected EOF, got %v", err)
	}
}

func makeRawFrame(typ byte, payload []byte) []byte {
	out := make([]byte, HeaderSize+len(payload))
	binary.BigEndian.PutUint32(out[:4], uint32(len(payload)))
	out[4] = typ
	copy(out[5:], payload)
	return out
}

func TestReadFrameLimits(t *testing.T) {
	// Control frame over the limit, header-only (payload doesn't need to exist).
	hdr := make([]byte, HeaderSize)
	binary.BigEndian.PutUint32(hdr[:4], MaxControlSize+1)
	hdr[4] = FrameControl
	if _, _, err := ReadFrame(bytes.NewReader(hdr)); !errors.Is(err, ErrFrameTooLarge) {
		t.Errorf("oversized control: %v", err)
	}
	// Data frame over the limit.
	binary.BigEndian.PutUint32(hdr[:4], MaxDataSize+1)
	hdr[4] = FrameData
	if _, _, err := ReadFrame(bytes.NewReader(hdr)); !errors.Is(err, ErrFrameTooLarge) {
		t.Errorf("oversized data: %v", err)
	}
	// Unknown type.
	hdr[4] = 0x7f
	binary.BigEndian.PutUint32(hdr[:4], 4)
	if _, _, err := ReadFrame(bytes.NewReader(hdr)); !errors.Is(err, ErrUnknownFrame) {
		t.Errorf("unknown frame: %v", err)
	}
	// Zero length.
	binary.BigEndian.PutUint32(hdr[:4], 0)
	hdr[4] = FrameControl
	if _, _, err := ReadFrame(bytes.NewReader(hdr)); !errors.Is(err, ErrEmptyFrame) {
		t.Errorf("empty frame: %v", err)
	}
	// Truncated payload.
	full := makeRawFrame(FrameControl, []byte(`{"v":1,"type":"ping","nonce":"abc"}`))
	if _, _, err := ReadFrame(bytes.NewReader(full[:len(full)-3])); err == nil {
		t.Error("truncated frame accepted")
	}
	// Truncated header.
	if _, _, err := ReadFrame(bytes.NewReader([]byte{1, 2})); err == nil {
		t.Error("truncated header accepted")
	}
}

func TestDecodeControlMalformedJSON(t *testing.T) {
	for _, payload := range [][]byte{
		[]byte(`{`),
		[]byte(`[]`),
		[]byte(`null`),
		[]byte(`{"v":1,"type":"offer","transfer_id":5}`),
	} {
		if _, err := DecodeControl(payload); err == nil {
			t.Errorf("accepted malformed payload %q", payload)
		}
	}
}

func TestWriterValidation(t *testing.T) {
	var buf bytes.Buffer
	w := NewWriter(&buf)
	var id [16]byte
	if err := w.WriteData(id, 0, nil); err == nil {
		t.Error("accepted empty data chunk")
	}
	if err := w.WriteData(id, 0, make([]byte, ChunkSize+1)); err == nil {
		t.Error("accepted oversized chunk")
	}
	if err := w.WriteData(id, -1, []byte("x")); err == nil {
		t.Error("accepted negative offset")
	}
	if buf.Len() != 0 {
		t.Errorf("rejected frames wrote %d bytes", buf.Len())
	}
}

func TestTransferIDHelpers(t *testing.T) {
	id, err := NewTransferID()
	if err != nil || !IsValidTransferID(id) {
		t.Fatalf("NewTransferID: %q %v", id, err)
	}
	b, err := TransferIDBytes(id)
	if err != nil {
		t.Fatal(err)
	}
	var want [16]byte
	for i := 0; i < 16; i++ {
		var hi, lo byte
		for _, c := range id[i*2 : i*2+2] {
			v := byte(0)
			switch {
			case c >= '0' && c <= '9':
				v = byte(c - '0')
			case c >= 'a' && c <= 'f':
				v = byte(c-'a') + 10
			}
			hi, lo = lo, v
			_ = hi
		}
		want[i] = lo
		// recompute properly
		hiV := hexVal(id[i*2])
		loV := hexVal(id[i*2+1])
		want[i] = hiV<<4 | loV
	}
	if b != want {
		t.Fatalf("TransferIDBytes mismatch: %x vs %x", b, want)
	}
	if _, err := TransferIDBytes("nope"); err == nil {
		t.Error("accepted invalid transfer ID")
	}
}

func hexVal(c byte) byte {
	switch {
	case c >= '0' && c <= '9':
		return c - '0'
	case c >= 'a' && c <= 'f':
		return c - 'a' + 10
	}
	return 0
}

func TestEncodeControlSetsVersion(t *testing.T) {
	c := &Control{T: TypePing, Nonce: "abcd"}
	b, err := EncodeControl(c)
	if err != nil {
		t.Fatal(err)
	}
	if !bytes.Contains(b, []byte(`"v":1`)) {
		t.Fatalf("version not set: %s", b)
	}
}

func TestPairBeginRequiresSessionID(t *testing.T) {
	c := NewControl(TypePairBegin)
	if err := c.Validate(); err == nil {
		t.Fatal("pair_begin without session_id accepted")
	}
	c.SessionID = strings.Repeat("ab", 16)
	if err := c.Validate(); err != nil {
		t.Fatalf("valid pair_begin rejected: %v", err)
	}
	c.SessionID = "XYZ"
	if err := c.Validate(); err == nil {
		t.Fatal("pair_begin with malformed session_id accepted")
	}
}
