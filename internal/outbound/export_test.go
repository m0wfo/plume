package outbound

func SentMessageID(host, answer string) string {
	return (&Sender{host: host}).sentMessageID(answer)
}
