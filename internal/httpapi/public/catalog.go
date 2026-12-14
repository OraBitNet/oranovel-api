package public

import "github.com/gin-gonic/gin"

// RegisterCatalog 挂载前端 SSR 与客户端交互所需的公开读接口。
//
// 处理器都在 api 包（Deps 是 api.Deps 的别名，方法只能定义在 api 包内），
// 这里只负责路由形状。调用方应把它挂在 /api/v1/user 之下。
func RegisterCatalog(g *gin.RouterGroup, d Deps) {
	g.GET("/home", d.CatalogHome)
	g.GET("/novels", d.CatalogNovels)
	g.GET("/novels/:id", d.CatalogNovelDetail)
	g.GET("/novels/:id/toc", d.CatalogNovelTOC)
	g.GET("/novels/:id/chapters/:cid", d.CatalogChapter)
	g.GET("/novels/:id/reviews", d.CatalogReviews)
	g.GET("/categories", d.CatalogCategories)
	g.GET("/tags", d.CatalogTags)
	g.GET("/search", d.CatalogSearch)
	g.GET("/lists", d.CatalogLists)
	g.GET("/lists/:id", d.CatalogListDetail)
	g.GET("/forum", d.CatalogForumIndex)
	g.GET("/forum/p/:slug", d.CatalogForumPlate)
	g.GET("/forum/t/:id", d.CatalogForumTopic)
	g.GET("/profile/:username", d.CatalogProfile)
	// 站点内容页：协议与公告。三个接口都只读发布快照。
	g.GET("/legal", d.CatalogLegal)
	// 作者主合同公示：只读最新发布快照，签约条款对公众可见。
	g.GET("/author-agreement", d.CatalogAuthorAgreement)
	g.GET("/pages", d.CatalogPages)
	g.GET("/pages/:slug", d.CatalogPageDetail)
}
