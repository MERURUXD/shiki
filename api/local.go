package api

// LocalRoot is visible only to administrators. Path is on the server.
type LocalRoot struct {
	ID      string `json:"id"`
	Path    string `json:"path"`
	Offline bool   `json:"offline"`
	Books   int    `json:"books"`
}
type AddLocalRoot struct {
	Path string `json:"path"`
}
type LocalScanResult struct {
	Books  int `json:"books"`
	Failed int `json:"failed"`
}
