//go:build !unix

package llmshim

const (
	openNoFollowFlags = 0
	openReadSafeFlags = 0
)
