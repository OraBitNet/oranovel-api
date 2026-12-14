package novel

import (
	"strconv"
	"strings"
)

// 物化路径约定：每个节点存成 "/1/5/12/"，根节点为 "/"。
//
// 这样「子树查询」就是 path LIKE '/1/5/%'，一次索引扫描覆盖全部分支，
// 无需递归 CTE；移动子树则是给前缀做整体替换。

// buildPath 由父路径和自己的 id 拼出本节点路径。
// 父路径可以是 "" 或 "/"（表示根），此时结果为 "/{id}/"。
func buildPath(parentPath string, id int64) string {
	parent := strings.TrimRight(parentPath, "/")
	if parent == "" {
		return "/" + strconv.FormatInt(id, 10) + "/"
	}
	return parent + "/" + strconv.FormatInt(id, 10) + "/"
}

// rebasePath 把 path 的前缀 oldPrefix 换成 newPrefix（含节点自身，对应 SQL 的
// newPrefix || substr(path, length(oldPrefix)+1)）。path 不是 oldPrefix 的后代时返回原值。
func rebasePath(path, oldPrefix, newPrefix string) string {
	if path == oldPrefix {
		return newPrefix
	}
	if !strings.HasPrefix(path, oldPrefix) {
		return path
	}
	return newPrefix + strings.TrimPrefix(path, oldPrefix)
}

// isDescendant 判断 path 是否为 ancestor 的严格后代（不含节点自身）。
func isDescendant(path, ancestor string) bool {
	if path == "" || ancestor == "" || path == ancestor {
		return false
	}
	return strings.HasPrefix(path, ancestor)
}

// pathDepth 返回路径里的节点层级（"/1/5/12/" 为 3，"/" 为 0）。
func pathDepth(path string) int {
	trimmed := strings.Trim(path, "/")
	if trimmed == "" {
		return 0
	}
	return strings.Count(trimmed, "/") + 1
}

// normalizeParentPath 把父路径统一成以 "/" 结尾的形式；空与 "/" 都表示根。
func normalizeParentPath(p string) string {
	if p == "" {
		return "/"
	}
	if !strings.HasSuffix(p, "/") {
		return p + "/"
	}
	return p
}

// likePrefix 返回用于 path LIKE 的前缀模式（转义由调用方用参数绑定完成）。
func likePrefix(path string) string {
	return normalizeParentPath(path) + "%"
}
