// Package graphcodec owns Lantern Graph JSON and backup stream encoding.
package graphcodec

import (
	"bufio"
	"encoding/json"
	"errors"
	"fmt"
	"io"

	"google.golang.org/protobuf/encoding/protodelim"

	pb "github.com/anaregdesign/lantern/pb/graph/v1"
)

// Format selects the framing for a snapshot stream.
type Format int

const (
	// FormatProto uses length-delimited protobuf records.
	FormatProto Format = iota
	// FormatNDJSON uses one JSON object per line.
	FormatNDJSON
)

// WriteSnapshotRecord writes one frame in the selected format.
func WriteSnapshotRecord(w *bufio.Writer, f Format, rec *pb.BackupSnapshotResponse) error {
	if f == FormatNDJSON {
		line, err := marshalNDJSONRecord(rec)
		if err != nil {
			return err
		}
		if _, err := w.Write(line); err != nil {
			return err
		}
		return w.WriteByte('\n')
	}
	_, err := protodelim.MarshalTo(w, rec)
	return err
}

// marshalNDJSONRecord renders a backup frame as a single JSON object,
// splicing a "kind" discriminator onto MarshalVertexJSON / MarshalEdgeJSON
// output so the line is self-describing.
func marshalNDJSONRecord(rec *pb.BackupSnapshotResponse) ([]byte, error) {
	switch x := rec.GetRecord().(type) {
	case *pb.BackupSnapshotResponse_Vertex:
		b, err := MarshalVertexJSON(x.Vertex)
		if err != nil {
			return nil, err
		}
		return spliceKind("vertex", b), nil
	case *pb.BackupSnapshotResponse_Edge:
		b, err := MarshalEdgeJSON(x.Edge)
		if err != nil {
			return nil, err
		}
		return spliceKind("edge", b), nil
	default:
		return nil, errors.New("backup: record has no vertex or edge")
	}
}

// spliceKind inserts {"kind":"<kind>", ...} as the first member of a JSON
// object produced by Marshal*JSON.
func spliceKind(kind string, obj []byte) []byte {
	if len(obj) <= 2 { // "{}" — no other members
		return []byte(`{"kind":"` + kind + `"}`)
	}
	prefix := []byte(`{"kind":"` + kind + `",`)
	return append(prefix, obj[1:]...)
}

// SnapshotDecoder yields successive frames from a dump, hiding the
// format-specific framing behind Next().
type SnapshotDecoder struct {
	format Format
	br     *bufio.Reader
	sc     *bufio.Scanner
	lineNo int
}

// NewSnapshotDecoder reads the selected stream format from r.
func NewSnapshotDecoder(r io.Reader, f Format) *SnapshotDecoder {
	d := &SnapshotDecoder{format: f}
	if f == FormatNDJSON {
		d.sc = bufio.NewScanner(r)
		// Match the bulk loader's generous line cap so large base64/string
		// values don't trip bufio.Scanner's default 64 KiB token limit.
		d.sc.Buffer(make([]byte, 64*1024), 8*1024*1024)
	} else {
		d.br = bufio.NewReader(r)
	}
	return d
}

// Next returns the next frame, or io.EOF at a clean end of stream.
func (d *SnapshotDecoder) Next() (*pb.BackupSnapshotResponse, error) {
	if d.format == FormatNDJSON {
		for d.sc.Scan() {
			d.lineNo++
			if len(d.sc.Bytes()) == 0 {
				continue
			}
			rec, err := parseNDJSONRecord(d.sc.Bytes())
			if err != nil {
				return nil, fmt.Errorf("line %d: %w", d.lineNo, err)
			}
			return rec, nil
		}
		if err := d.sc.Err(); err != nil {
			return nil, err
		}
		return nil, io.EOF
	}
	var rec pb.BackupSnapshotResponse
	if err := protodelim.UnmarshalFrom(d.br, &rec); err != nil {
		return nil, err // io.EOF at a clean end
	}
	return &rec, nil
}

// parseNDJSONRecord routes one JSON line by its "kind" discriminator,
// reusing UnmarshalVertexJSON / UnmarshalEdgeJSON (both ignore the extra
// "kind" field).
func parseNDJSONRecord(line []byte) (*pb.BackupSnapshotResponse, error) {
	var disc struct {
		Kind string `json:"kind"`
	}
	if err := json.Unmarshal(line, &disc); err != nil {
		return nil, err
	}
	switch disc.Kind {
	case "vertex":
		v, err := UnmarshalVertexJSON(line)
		if err != nil {
			return nil, err
		}
		return &pb.BackupSnapshotResponse{Record: &pb.BackupSnapshotResponse_Vertex{Vertex: v}}, nil
	case "edge":
		e, err := UnmarshalEdgeJSON(line)
		if err != nil {
			return nil, err
		}
		return &pb.BackupSnapshotResponse{Record: &pb.BackupSnapshotResponse_Edge{Edge: e}}, nil
	default:
		return nil, fmt.Errorf("unknown or missing kind %q", disc.Kind)
	}
}
