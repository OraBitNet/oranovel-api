package contract

// Application event names shared by core modules. Keeping these constants in
// the internal contract package avoids a dependency on the retired plugin SDK.
const (
	EventContentPublished    = "content.published"
	EventPurchasePaid        = "purchase.paid"
	EventEngagementRead      = "engagement.read"
	EventEngagementBookmark  = "engagement.bookmark"
	EventEngagementReview    = "engagement.review"
	EventEngagementLike      = "engagement.like"
	EventEngagementFan       = "engagement.fan_support"
	EventRecommendationClick = "recommendation.clicked"
)
