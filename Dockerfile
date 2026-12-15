FROM golang:1.27 AS build
WORKDIR /src
COPY . .
RUN CGO_ENABLED=0 go build -trimpath -ldflags="-s -w" -o /pop-the-bubbles .

FROM gcr.io/distroless/static-debian12:nonroot
COPY --from=build /pop-the-bubbles /pop-the-bubbles
ENV POP_DATA=/data POP_ADDR=:8080
VOLUME /data
EXPOSE 8080
ENTRYPOINT ["/pop-the-bubbles"]
