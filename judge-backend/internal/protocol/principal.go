package protocol

// Principal 表示经服务端会话鉴权后的中性请求主体，供各业务服务层使用而不依赖 identity 包（§4.2）。
type Principal struct {
	UserID      uint64
	Username    string
	DisplayName string
	Role        UserRole
	SessionID   uint64
	TokenHash   string
}
