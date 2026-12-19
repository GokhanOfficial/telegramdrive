Production sources from github.com/bodgit/sevenzip v1.6.5, under LICENSE.
In types.go, cap header array lengths and substream counts before allocation
and stop excess names during scanning. The same parser handles encoded headers.
TelegramDrive configures MaxHeaderItems while holding sevenMu for the entire
reader lifetime. Recheck all allocation sites when updating upstream.
