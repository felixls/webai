FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod main.go server.go command.go stt.go tools.go ./
COPY web ./web
RUN CGO_ENABLED=0 go build -ldflags="-s -w" -o webai .

FROM alpine:3.23
RUN apk add --no-cache ca-certificates
WORKDIR /app
COPY --from=build /src/webai .
EXPOSE 8090
ENTRYPOINT ["./webai"]