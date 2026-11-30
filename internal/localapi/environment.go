package localapi

import (
	"encoding/json"
	"net/http"
	"net/url"
	"path/filepath"

	"github.com/romanvolkov/flows/internal/envvars"
)

type environmentVariable struct {
	Name  string `json:"name"`
	Value string `json:"value"`
}

func environmentVariables(w http.ResponseWriter, r *http.Request, index string) {
	switch r.Method {
	case http.MethodGet:
		names, err := envvars.List(index)
		if err != nil {
			writeError(w, 500, "environment_list_failed", "could not list stored environment variables")
			return
		}
		writeJSON(w, 200, map[string][]string{"names": names})
	case http.MethodPut:
		var item environmentVariable
		if err := json.NewDecoder(http.MaxBytesReader(w, r.Body, MaxBodyBytes)).Decode(&item); err != nil {
			writeError(w, 400, "invalid_body", "invalid environment variable")
			return
		}
		if err := envvars.Save(index, item.Name, item.Value); err != nil {
			writeError(w, 400, "environment_save_failed", err.Error())
			return
		}
		writeJSON(w, 200, map[string]string{"name": item.Name})
	case http.MethodDelete:
		name, err := url.PathUnescape(filepath.Base(r.URL.Path))
		if err != nil || name == "environment" || name == "." {
			writeError(w, 400, "invalid_name", "invalid environment variable name")
			return
		}
		if err := envvars.Delete(index, name); err != nil {
			writeError(w, 400, "environment_delete_failed", err.Error())
			return
		}
		writeJSON(w, 200, map[string]string{"deleted": name})
	default:
		w.Header().Set("Allow", "GET, PUT, DELETE")
		writeError(w, 405, "method_not_allowed", "unsupported request method")
	}
}
