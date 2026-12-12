package model

const (
	RatingSafe  = "safe"
	RatingMixed = "mixed"
	RatingAdult = "adult"
)

// A legacy warning says a source may contain adult material. It cannot
// distinguish an adult-only catalog from a mixed one.
func NormalizeRating(rating string, nsfw bool) string {
	switch rating {
	case RatingSafe, RatingMixed, RatingAdult:
		return rating
	}
	if nsfw {
		return RatingMixed
	}
	return RatingSafe
}
