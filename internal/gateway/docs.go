package gateway

import (
	"fmt"
	"io"
	"net/http"
	"strings"
)

const catalogueHTML = `<!doctype html>
<html lang="ru"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1">
<title>Alfa Future Hack API</title><style>body{font:16px system-ui,sans-serif;max-width:760px;margin:3rem auto;padding:0 1rem;color:#20242a}li{margin:.7rem 0}code{background:#f2f4f7;padding:.15rem .35rem;border-radius:4px}</style></head>
<body><h1>API Gateway</h1><p>Документация downstream-сервисов через единый локальный адрес.</p>
<ul><li><a href="/api/account-service/docs">Account-Service Swagger UI</a> (upstream OpenAPI без изменений)</li>
<li><a href="/api/business-impact-service/docs">Business Impact Swagger UI</a> · <a href="/api/business-impact-service/redoc">ReDoc</a></li>
<li><a href="/api/insight-service/docs">Insight-Service Swagger UI</a> · <a href="/api/insight-service/redoc">ReDoc</a></li></ul>
<p>Проверка процесса: <code>GET /healthz</code>. Проверка доступности всех upstream: <code>GET /readyz</code>.</p>
<pre>curl -i http://localhost:8088/readyz
curl -i -X POST http://localhost:8088/api/account-service/auth/refresh \
  -H 'Content-Type: application/json' -d '{"refresh_token":"&lt;token&gt;"}'</pre>
<p>Account-Service выдаёт токен; Gateway передаёт его без проверки или изменения. Для BI используйте токен с ожидаемой аудиторией <code>account-api</code>.</p>
</body></html>`

func serveCatalogue(w http.ResponseWriter, r *http.Request) {
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.WriteHeader(http.StatusOK)
	if r.Method != http.MethodHead {
		_, _ = io.WriteString(w, catalogueHTML)
	}
}

func isServiceDocsPath(service serviceName, path string) bool {
	prefix := prefixForService(service)
	if prefix == "" {
		return false
	}
	return path == prefix+"/docs" || path == prefix+"/docs/" || path == prefix+"/redoc" || path == prefix+"/redoc/"
}

func prefixForService(service serviceName) string {
	switch service {
	case serviceBusinessImpact:
		return businessImpactPrefix
	case serviceInsight:
		return insightPrefix
	default:
		return ""
	}
}

func serveServiceDocs(w http.ResponseWriter, r *http.Request, service serviceName, path string) {
	prefix := prefixForService(service)
	if prefix == "" {
		writeJSON(w, r, http.StatusNotFound, map[string]string{"error": "not found"})
		return
	}
	openAPIURL := prefix + "/openapi.json"
	isRedoc := strings.HasPrefix(path, prefix+"/redoc")
	w.Header().Set("Content-Type", "text/html; charset=utf-8")
	w.Header().Set("Cache-Control", "no-store")
	w.Header().Set("Content-Security-Policy", "default-src 'none'; script-src 'self' 'unsafe-inline' https://cdn.jsdelivr.net; style-src 'self' 'unsafe-inline' https://cdn.jsdelivr.net; connect-src 'self'; img-src 'self' data:; font-src 'self' https://cdn.jsdelivr.net")
	w.WriteHeader(http.StatusOK)
	if r.Method == http.MethodHead {
		return
	}
	var page string
	if isRedoc {
		page = fmt.Sprintf(`<!doctype html>
<html lang="ru"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>%s ReDoc</title></head>
<body><redoc spec-url="%s"></redoc><script src="https://cdn.jsdelivr.net/npm/redoc@2/bundles/redoc.standalone.js"></script></body></html>`, service, openAPIURL)
	} else {
		page = fmt.Sprintf(`<!doctype html>
<html lang="ru"><head><meta charset="utf-8"><meta name="viewport" content="width=device-width,initial-scale=1"><title>%s Swagger UI</title>
<link rel="stylesheet" href="https://cdn.jsdelivr.net/npm/swagger-ui-dist@5/swagger-ui.css"></head>
<body><div id="swagger-ui"></div><script src="https://cdn.jsdelivr.net/npm/swagger-ui-dist@5/swagger-ui-bundle.js"></script>
<script>window.onload=function(){SwaggerUIBundle({url:%q,dom_id:'#swagger-ui',deepLinking:true,persistAuthorization:false});};</script></body></html>`, service, openAPIURL)
	}
	_, _ = io.WriteString(w, page)
}
