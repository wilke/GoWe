//go:build !unix

package staging

// shockOpenNoFollow: no O_NOFOLLOW on this platform (O_EXCL alone refuses an
// existing path, a link included).
const shockOpenNoFollow = 0
