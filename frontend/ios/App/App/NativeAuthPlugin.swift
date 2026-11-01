import AuthenticationServices
import Capacitor
import UIKit

/// 以 ASWebAuthenticationSession 完成 Google OAuth。
///
/// 為什麼不用 @capacitor/browser：SFSafariViewController（Browser 外掛在 iOS 的實作）
/// 無法把 `com.forum.app://` 回呼交還給 app。ASWebAuthenticationSession 可以攔截
/// 自訂 scheme 並把完整 callback URL 交回 JS，因此後端 `/auth/handoff` 那套一次性
/// code 交換流程可以原封不動沿用。
///
/// 為什麼 prefersEphemeralWebBrowserSession 必須是 false：後端的 OAuth state nonce
/// 綁在 `FORUM_oauth_state` cookie 上（Path=/auth、SameSite=Lax）。臨時瀏覽器工作階段
/// 不會保留這份 cookie，回呼時的 state 驗證必然失敗。
@objc(NativeAuthPlugin)
public class NativeAuthPlugin: CAPPlugin, CAPBridgedPlugin {
    public let identifier = "NativeAuthPlugin"
    public let jsName = "NativeAuth"
    public let pluginMethods: [CAPPluginMethod] = [
        CAPPluginMethod(name: "startLogin", returnType: CAPPluginReturnPromise)
    ]

    private var authSession: ASWebAuthenticationSession?

    @objc func startLogin(_ call: CAPPluginCall) {
        guard let urlString = call.getString("url"), let url = URL(string: urlString) else {
            call.reject("Invalid login URL")
            return
        }

        DispatchQueue.main.async { [weak self] in
            guard let self = self else { return }
            self.authSession?.cancel()

            let session = ASWebAuthenticationSession(
                url: url,
                callbackURLScheme: "com.forum.app"
            ) { [weak self] callbackURL, error in
                self?.authSession = nil

                if let error = error {
                    let nsError = error as NSError
                    if nsError.domain == ASWebAuthenticationSessionErrorDomain,
                       nsError.code == ASWebAuthenticationSessionError.canceledLogin.rawValue {
                        call.reject("Login cancelled", "CANCELLED")
                    } else {
                        call.reject(error.localizedDescription)
                    }
                    return
                }

                guard let callbackURL = callbackURL else {
                    call.reject("Login did not return a callback URL")
                    return
                }
                call.resolve(["url": callbackURL.absoluteString])
            }

            session.presentationContextProvider = self
            session.prefersEphemeralWebBrowserSession = false
            self.authSession = session

            if !session.start() {
                self.authSession = nil
                call.reject("Unable to start authentication session")
            }
        }
    }
}

extension NativeAuthPlugin: ASWebAuthenticationPresentationContextProviding {
    public func presentationAnchor(for session: ASWebAuthenticationSession) -> ASPresentationAnchor {
        if let window = bridge?.viewController?.view.window {
            return window
        }
        if let window = UIApplication.shared.connectedScenes
            .compactMap({ $0 as? UIWindowScene })
            .flatMap({ $0.windows })
            .first(where: { $0.isKeyWindow }) {
            return window
        }
        return ASPresentationAnchor()
    }
}
