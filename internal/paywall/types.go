package paywall

// CheckRequest contains the inputs needed for the four-level paywall.
type CheckRequest struct {
	UserID            int64
	MediaType         string
	SeriesID          int64
	EpisodeID         int64
	EpisodeNo         int
	IsVIPContract     bool
	PaywallMode       string
	FreeEpisodeCount  int
	VIPDiscountBP     int64
	BuyoutPriceCoins  int64
	EpisodeAccessType string
	EpisodeBaseCoins  int64
	IsAccessOverride  bool
	AutoSubscribeOn   bool
	IsVIP             bool
	FlashFreeHit      bool
}
