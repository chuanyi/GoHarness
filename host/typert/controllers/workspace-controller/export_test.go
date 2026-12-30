package workspacecontroller

// SetDocumentsDirectory swaps the Documents resolver for a test and
// returns the restore func.
func SetDocumentsDirectory(f func() (string, error)) func() {
	prev := documentsDirectory
	documentsDirectory = f
	return func() { documentsDirectory = prev }
}
