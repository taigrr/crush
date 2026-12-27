package proto

// GitSyncRepoStatus says what a node holds at a project root.
type GitSyncRepoStatus string

const (
	// GitSyncPresent: a git checkout that takes branch updates.
	GitSyncPresent GitSyncRepoStatus = "present"
	// GitSyncMissing: nothing (or only an empty skeleton) that a
	// bootstrap may turn into a checkout.
	GitSyncMissing GitSyncRepoStatus = "missing"
	// GitSyncUnsupported: something else that sync must leave alone.
	GitSyncUnsupported GitSyncRepoStatus = "unsupported"
)

// GitSyncRoot names a project root on the sending node. HomeRel, when
// set, is Root relative to the sender's home directory; the receiver
// maps it under its own home, so /Users/me/proj on macOS and
// /home/me/proj on Linux are the same project.
type GitSyncRoot struct {
	Root    string `json:"root"`
	HomeRel string `json:"home_rel,omitempty"`
}

// GitSyncSummaryRequest asks a node what it holds for each root.
type GitSyncSummaryRequest struct {
	Roots []GitSyncRoot `json:"roots"`
}

// GitSyncRepoState is one root's state on the answering node.
type GitSyncRepoState struct {
	Status GitSyncRepoStatus `json:"status"`
	// Versions maps each origin node to the branch snapshot version held.
	Versions map[string]int64 `json:"versions,omitempty"`
}

// GitSyncSummaryResponse maps each requested root, by the sender's
// Root, to its state.
type GitSyncSummaryResponse struct {
	Repos map[string]GitSyncRepoState `json:"repos"`
}

// GitSyncSendResponse reports what a node did with a branch update.
type GitSyncSendResponse struct {
	Applied      bool `json:"applied"`
	Bootstrapped bool `json:"bootstrapped,omitempty"`
}
