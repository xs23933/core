package main

import (
	"net/http"
	"time"

	"github.com/xs23933/core/v3"
	"github.com/xs23933/core/v3/websocket"
)

// 本地演示只提供固定的公开主题。受保护端点须在升级前鉴权并在投递前复核权限。
func main() {
	app := core.New()
	topics := websocket.NewSubscriptionManager[string]()
	app.GET("/ws", websocket.New().WithManager(nil).
		WithOptions(websocket.Options{
			CheckOrigin: func(r *http.Request) bool { return r.Header.Get("Origin") == "" },
			ReadLimit:   1024, ReadTimeout: time.Minute, WriteTimeout: 5 * time.Second,
		}).
		OnConnect(func(c *websocket.Conn) {
			topics.Subscribe(c, "news")
		}).
		OnMessage(func(c *websocket.Conn, mt websocket.MessageType, b []byte) {
			if mt != websocket.TextMessage {
				return
			}
			switch string(b) {
			case "all":
				topics.Replace(c, "news", "status")
			case "news":
				topics.Replace(c, "news")
			case "pause":
				topics.Remove(c)
			default:
				c.TrySend([]byte("unknown selection"))
				return
			}
			c.TrySend([]byte("subscribed"))
		}).Handler())
	// 每次 HTTP 请求触发一次演示事件，重叠的订阅只入队一次。
	app.POST("/demo", func(c core.Ctx) error {
		return c.JSON(topics.SendToTopics([]byte("public update"), "status", "news"))
	})
	if err := app.Run(); err != nil {
		core.Erro("websocket stopped error_type=%T", err)
	}
}
