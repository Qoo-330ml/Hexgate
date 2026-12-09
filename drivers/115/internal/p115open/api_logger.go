package p115open

import "time"

func logOpenAPIEvent(_, _ string, _ int, _ time.Duration, _ bool, _, _ string) {}

func truncateLogURL(url string) string {
	if len(url) > 200 {
		return url[:200] + "..."
	}
	return url
}
