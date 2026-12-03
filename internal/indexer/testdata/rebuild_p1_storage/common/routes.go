package p

import "net/http"

func Register(m *http.ServeMux) {
	m.HandleFunc("POST /items", Serve)
}
