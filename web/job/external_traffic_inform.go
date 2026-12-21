package job

import (
	"fmt"
	"time"

	"github.com/valyala/fasthttp"
)

func postExternalTrafficInform(uri string, body []byte, timeout time.Duration) error {
	if timeout <= 0 {
		return fmt.Errorf("external traffic inform timeout must be positive")
	}
	request := fasthttp.AcquireRequest()
	defer fasthttp.ReleaseRequest(request)
	request.Header.SetMethod(fasthttp.MethodPost)
	request.Header.SetContentType("application/json; charset=UTF-8")
	request.SetBody(body)
	request.SetRequestURI(uri)

	response := fasthttp.AcquireResponse()
	defer fasthttp.ReleaseResponse(response)
	if err := fasthttp.DoTimeout(request, response, timeout); err != nil {
		return err
	}
	if status := response.StatusCode(); status < fasthttp.StatusOK || status >= fasthttp.StatusMultipleChoices {
		return fmt.Errorf("external traffic inform returned HTTP status %d", status)
	}
	return nil
}
