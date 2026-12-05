package types

// ReconstructBranchHistory rebuilds the active linear branch from headID up to
// the root or nearest ResetBranch compaction node, guarding against accidental cycles.
func ReconstructBranchHistory(nodes map[string]*HistoryNode, headID *string) ([]*HistoryNode, []Message) {
	if headID == nil || *headID == "" {
		return nil, nil
	}
	var branch []*HistoryNode
	visited := make(map[string]struct{})
	curID := *headID
	for curID != "" {
		if _, seen := visited[curID]; seen {
			break
		}
		visited[curID] = struct{}{}
		node, ok := nodes[curID]
		if !ok || node == nil {
			break
		}
		branch = append(branch, node)
		if node.ResetBranch {
			break
		}
		if node.ParentID == nil {
			break
		}
		curID = *node.ParentID
	}
	for i, j := 0, len(branch)-1; i < j; i, j = i+1, j-1 {
		branch[i], branch[j] = branch[j], branch[i]
	}
	messages := make([]Message, len(branch))
	for i, n := range branch {
		messages[i] = n.Message
	}
	return branch, messages
}
