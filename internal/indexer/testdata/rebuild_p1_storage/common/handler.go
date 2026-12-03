package p

import "net/http"

type Payload struct {
	ID string
}

func Serve(w http.ResponseWriter, r *http.Request) {
	WriteJSON(w, http.StatusCreated, Payload{ID: "p"})
}
