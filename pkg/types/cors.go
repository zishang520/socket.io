package types

import (
	"net/http"
	"regexp"
	"strings"
)

type (
	Cors struct {
		// Supported types: string, []string, []any, *regexp.Regexp, bool, func(string) bool
		Origin any
		// Supported types: string, []string
		Methods any
		// Supported types: nil, string, []string
		AllowedHeaders any
		// Supported types: nil, string, []string
		Headers any
		// Supported types: string, []string
		ExposedHeaders       any
		MaxAge               string
		Credentials          bool
		PreflightContinue    bool
		OptionsSuccessStatus int
	}

	Kv struct {
		Key   string
		Value string
	}
)

func (c *Cors) IsOriginAllowed(origin string, allowedOrigin any) bool {
	switch v := allowedOrigin.(type) {
	case []any:
		for _, value := range v {
			if c.IsOriginAllowed(origin, value) {
				return true
			}
		}
	case []string:
		for _, value := range v {
			if strings.EqualFold(origin, value) {
				return true
			}
		}
	case func(string) bool:
		return v(origin)
	case string:
		if v == "*" {
			return true
		}
		return strings.EqualFold(origin, v)
	case *regexp.Regexp:
		return v.MatchString(origin)
	case bool:
		return v
	}
	return false
}

// setCorsHeaderList accepts the two public header-list forms and omits empty lists.
func setCorsHeaderList(headers http.Header, key string, value any) {
	switch values := value.(type) {
	case string:
		if len(values) > 0 {
			headers.Set(key, values)
		}
	case []string:
		if len(values) > 0 {
			headers.Set(key, strings.Join(values, ","))
		}
	}
}

func setCorsVary(headers http.Header, vary []string) {
	current := headers.Values("Vary")
	if len(current) == 0 {
		headers.Set("Vary", strings.Join(vary, ", "))
		return
	}

	fields := make([]string, 0, 8)
	seen := make(map[string]struct{})
	for _, line := range current {
		for field := range strings.SplitSeq(line, ",") {
			field = strings.TrimSpace(field)
			if field == "*" {
				headers.Set("Vary", "*")
				return
			}
			key := strings.ToLower(field)
			if _, ok := seen[key]; !ok && field != "" {
				fields = append(fields, field)
				seen[key] = struct{}{}
			}
		}
	}
	for _, field := range vary {
		key := strings.ToLower(field)
		if _, ok := seen[key]; !ok && field != "" {
			fields = append(fields, field)
			seen[key] = struct{}{}
		}
	}
	headers.Set("Vary", strings.Join(fields, ", "))
}

func CorsMiddleware(options *Cors, ctx *HttpContext, next func(error)) {
	if applyCors(options, ctx) {
		next(nil)
	}
}

// applyCors releases response ownership before the middleware continuation runs.
func applyCors(options *Cors, ctx *HttpContext) bool {
	method := ctx.Method()
	requestHeaders := ctx.Headers()
	requestOrigin := requestHeaders.Peek("Origin")
	origin, fixed := options.Origin.(string)
	vary := make([]string, 0, 2)
	var allowedOrigin string
	if requestOrigin != "" && fixed && origin == "*" && !options.Credentials {
		allowedOrigin = "*"
	} else {
		vary = append(vary, "Origin")
		if requestOrigin != "" && options.IsOriginAllowed(requestOrigin, options.Origin) {
			allowedOrigin = origin
			if !fixed || origin == "*" {
				allowedOrigin = requestOrigin
			}
		}
	}

	// The origin callback may wait for cancellation. Claim the response only
	// after it returns, before accessing headers that belong to the HTTP handler.
	if !ctx.BeginResponse() {
		return false
	}
	defer ctx.EndResponse()
	headers := ctx.ResponseHeaders()
	if allowedOrigin != "" {
		headers.Set("Access-Control-Allow-Origin", allowedOrigin)
	}
	if options.Credentials {
		headers.Set("Access-Control-Allow-Credentials", "true")
	}
	if method == http.MethodOptions {
		switch methods := options.Methods.(type) {
		case string:
			headers.Set("Access-Control-Allow-Methods", methods)
		case []string:
			headers.Set("Access-Control-Allow-Methods", strings.Join(methods, ","))
		}
		allowedHeaders := options.AllowedHeaders
		if allowedHeaders == nil {
			allowedHeaders = options.Headers
		}
		if allowedHeaders == nil {
			if requested := requestHeaders.Peek("Access-Control-Request-Headers"); requested != "" {
				headers.Set("Access-Control-Allow-Headers", requested)
				vary = append(vary, "Access-Control-Request-Headers")
			}
		} else {
			setCorsHeaderList(headers, "Access-Control-Allow-Headers", allowedHeaders)
		}
		if options.MaxAge != "" {
			headers.Set("Access-Control-Max-Age", options.MaxAge)
		}
	} else {
		setCorsHeaderList(headers, "Access-Control-Expose-Headers", options.ExposedHeaders)
	}

	if len(vary) > 0 {
		setCorsVary(headers, vary)
	}

	if method == http.MethodOptions && !options.PreflightContinue {
		headers.Set("Content-Length", "0")
		status := options.OptionsSuccessStatus
		if status < minStatusCode || status > maxStatusCode {
			status = http.StatusOK
		}
		_, _ = ctx.WriteResponse(status, nil)
		return false
	}
	return true
}

var defaultCors = &Cors{
	Origin:               `*`,
	Methods:              `GET,HEAD,PUT,PATCH,POST,DELETE`,
	PreflightContinue:    false,
	OptionsSuccessStatus: 204,
}

// MiddlewareWrapper applies defaults to a request-local copy of options.
// Configuration and its slices must not be mutated concurrently with requests.
func MiddlewareWrapper(options *Cors) func(*HttpContext, func(error)) {
	if options == nil {
		options = defaultCors
	}
	return func(ctx *HttpContext, next func(error)) {
		settings := *options
		if settings.Origin == nil {
			settings.Origin = defaultCors.Origin
		}

		if settings.Methods == nil {
			settings.Methods = defaultCors.Methods
		}

		if settings.OptionsSuccessStatus == 0 {
			settings.OptionsSuccessStatus = defaultCors.OptionsSuccessStatus
		}

		CorsMiddleware(&settings, ctx, next)
	}
}
