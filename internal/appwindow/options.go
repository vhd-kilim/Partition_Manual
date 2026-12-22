package appwindow

// Options describes the program window.
type Options struct {
	Title    string
	URL      string
	Language string // e.g. "pt-BR"; "" for that of Windows
	// CanClose returns why the window must stay open, or "".
	CanClose func() string
	// Quit closes the window from the program's side.
	Quit <-chan struct{}
}
