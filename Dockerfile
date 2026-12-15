FROM golang:1.23-alpine AS build
WORKDIR /src
COPY go.mod ./
COPY . .
RUN go mod tidy && CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /out/fincore .
FROM alpine:3.21
RUN addgroup -S fincore && adduser -S fincore -G fincore
WORKDIR /app
COPY --from=build /out/fincore /usr/local/bin/fincore
RUN mkdir -p /data && chown -R fincore:fincore /data
USER fincore
ENV FINCORE_ADDR=:8080 FINCORE_JOURNAL=/data/fincore.journal
EXPOSE 8080
VOLUME ["/data"]
ENTRYPOINT ["/usr/local/bin/fincore"]
