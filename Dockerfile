FROM golang:1.27-alpine AS build
WORKDIR /src
COPY go.mod go.sum ./
RUN go mod download
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /sms .

FROM alpine:3.20
RUN apk add --no-cache ca-certificates && adduser -D -H -s /sbin/nologin sms
WORKDIR /app
COPY --from=build /sms /app/sms
VOLUME /data
ENV SMS_DATA=/data SMS_ADDR=:8080
EXPOSE 8080
USER sms
ENTRYPOINT ["/app/sms"]
