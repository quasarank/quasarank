package pkg

import "os"

func read() {
	_ = os.Getenv("LAB_PORT")
	_, _ = os.LookupEnv("QUASARANK_API_KEY")
	_ = os.Getenv("HOME")
}
