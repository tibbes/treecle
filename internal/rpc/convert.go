// Package rpc exposes a library of outline documents over gRPC on a Unix
// domain socket.
package rpc

import (
	"fmt"
	"strings"

	"github.com/tibbes/treecle/internal/actions"
	"github.com/tibbes/treecle/internal/library"
	"github.com/tibbes/treecle/internal/outline"
	"github.com/tibbes/treecle/internal/pb"
)

// ToPB converts an outline node to protobuf.
func ToPB(n *outline.Node) *pb.Node {
	if n == nil {
		return nil
	}
	p := &pb.Node{Id: n.ID, Title: n.Title, Body: n.Body, HiddenChildren: int32(n.Hidden)}
	for _, c := range n.Children {
		p.Children = append(p.Children, ToPB(c))
	}
	return p
}

// FromPB converts a protobuf node to an outline node.
func FromPB(p *pb.Node) *outline.Node {
	if p == nil {
		return nil
	}
	n := &outline.Node{ID: p.Id, Title: p.Title, Body: p.Body, Hidden: int(p.HiddenChildren)}
	for _, c := range p.Children {
		n.Children = append(n.Children, FromPB(c))
	}
	return n
}

func pathToPB(path []library.PathEntry) []*pb.PathEntry {
	out := make([]*pb.PathEntry, len(path))
	for i, e := range path {
		out[i] = &pb.PathEntry{Id: e.ID, Title: e.Title}
	}
	return out
}

// PathFromPB converts a protobuf path.
func PathFromPB(path []*pb.PathEntry) []library.PathEntry {
	out := make([]library.PathEntry, len(path))
	for i, e := range path {
		out[i] = library.PathEntry{ID: e.Id, Title: e.Title}
	}
	return out
}

// FormatPath renders an ancestor path for humans and agents.
func FormatPath(path []library.PathEntry) string {
	if len(path) == 0 {
		return "(top level)"
	}
	parts := make([]string, len(path))
	for i, p := range path {
		parts[i] = fmt.Sprintf("%s {#%s}", p.Title, p.ID)
	}
	return strings.Join(parts, " > ")
}

// RunToPB converts an action run to protobuf.
func RunToPB(r actions.Run) *pb.Run {
	p := &pb.Run{Id: r.ID, Document: r.Document, NodeId: r.NodeID, Action: r.Action, State: pb.RunState(r.State),
		StartedUnixMs: r.Started.UnixMilli(), Output: r.Output}
	if !r.Done.IsZero() {
		p.DoneUnixMs = r.Done.UnixMilli()
	}
	return p
}
