package nats

import "time"

func SetStorePoll(w Worker, every time.Duration) { w.(*natsWorker).storePoll = every }
