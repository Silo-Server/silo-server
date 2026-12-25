package catalog

// SetFewBooks has pages and counts of books take a few books for many, until the test
// ends, so that a small shelf reads them in both ways.
func SetFewBooks(near, many int, cleanup func(func())) {
	oldNear, oldMany := nearBooks, manyEditions
	nearBooks, manyEditions = near, many
	cleanup(func() { nearBooks, manyEditions = oldNear, oldMany })
}
