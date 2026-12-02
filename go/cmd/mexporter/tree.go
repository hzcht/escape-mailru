package main

import (
	"encoding/json"
	"fmt"
	"os"
	"text/tabwriter"

	"mexporter/internal/layout"
)

// printTreeJSON writes the folder tree to stdout for scripts.
func printTreeJSON(nodes []*layout.Node) {
	type row struct {
		ID       string `json:"id"`
		Name     string `json:"name"`
		Parent   string `json:"parent"`
		Path     string `json:"path"`
		Messages int    `json:"messages"`
	}
	rows := make([]row, 0, len(nodes))
	for _, n := range nodes {
		rows = append(rows, row{
			ID:       n.ID.String(),
			Name:     n.Name,
			Parent:   n.Parent.String(),
			Path:     n.Path,
			Messages: n.MessagesTotal,
		})
	}
	raw, err := json.MarshalIndent(rows, "", "  ")
	if err != nil {
		logf("encode tree: %v", err)
		return
	}
	fmt.Println(string(raw))
}

// printTree writes the folder table to stdout.
func printTree(nodes []*layout.Node) {
	w := tabwriter.NewWriter(os.Stdout, 0, 4, 2, ' ', 0)
	_, _ = fmt.Fprintln(w, "ID\tMESSAGES\tPATH")
	for _, n := range nodes {
		_, _ = fmt.Fprintf(w, "%s\t%d\t%s\n", n.ID, n.MessagesTotal, n.Path)
	}
	if err := w.Flush(); err != nil {
		logf("print tree: %v", err)
	}
}
