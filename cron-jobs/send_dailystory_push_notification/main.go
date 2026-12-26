package main

import (
	"go-backend/internal/apps/dailystory/inngest"
	"go-backend/internal/common/pushbatch"
)

func main() {
	pushbatch.RunCron(inngest.PushSpec)
}
