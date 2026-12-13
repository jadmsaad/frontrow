// Command event-api serves the event catalog.
package main

import (
	"net/http"

	"frontrow/internal/service"
	"frontrow/services/event/internal/httpapi"
	"frontrow/services/event/internal/postgres"
	"frontrow/services/event/migrations"
)

func main() {
	service.Main(service.Config{
		Name:       "event-api",
		Migrations: migrations.FS,
		Routes: func(mux *http.ServeMux, deps service.Deps) {
			httpapi.NewHandler(postgres.NewStore(deps.Pool)).Register(mux)
		},
	})
}
