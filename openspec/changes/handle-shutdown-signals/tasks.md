## 1. Shutdown handling

- [x] 1.1 Add a regression test that signals a headless runner with a fake agent running
- [x] 1.2 Cancel agent invocations on `SIGTERM`, `SIGINT`, and `SIGHUP`
- [x] 1.3 Wait for process-group cleanup and stop the run as resumable
