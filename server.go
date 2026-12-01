package main

import (
	_ "embed"
	"encoding/json"
	"fmt"
	"net/http"
)

//go:embed index.html
var indexHTML []byte

func Serve(addr string) {
	http.HandleFunc("/", func(w http.ResponseWriter, r *http.Request) {
		w.Header().Set("Content-Type", "text/html; charset=utf-8")
		w.Write(indexHTML)
	})
	http.HandleFunc("/api/scenarios", func(w http.ResponseWriter, r *http.Request) {
		type item struct {
			Name string `json:"name"`
			Desc string `json:"desc"`
		}
		var out []item
		for _, s := range Corpus() {
			out = append(out, item{s.Name, s.Desc})
		}
		writeJSON(w, out)
	})
	http.HandleFunc("/api/run", func(w http.ResponseWriter, r *http.Request) {
		s := FindScenario(r.URL.Query().Get("name"))
		if s == nil {
			http.Error(w, "scenario not found", 404)
			return
		}
		writeJSON(w, RunScenario(s))
	})
	http.HandleFunc("/api/eval", func(w http.ResponseWriter, r *http.Request) {
		writeJSON(w, EvalCorpus())
	})
	http.HandleFunc("/api/batch", func(w http.ResponseWriter, r *http.Request) {
		ds, err := DiagnoseDir("testdata/services")
		if err != nil {
			http.Error(w, err.Error(), 500)
			return
		}
		writeJSON(w, ds)
	})
	fmt.Println("可视化页面: http://localhost" + addr)
	if err := http.ListenAndServe(addr, nil); err != nil {
		fmt.Println(err)
	}
}

func writeJSON(w http.ResponseWriter, v interface{}) {
	w.Header().Set("Content-Type", "application/json; charset=utf-8")
	json.NewEncoder(w).Encode(v)
}
