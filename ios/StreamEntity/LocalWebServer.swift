import Foundation
import Network

final class LocalWebServer {
    private var listener: NWListener?
    private let queue = DispatchQueue(label: "com.streamentity.localserver", qos: .userInitiated)
    private(set) var port: UInt16 = 0

    func start(completion: @escaping (UInt16) -> Void) {
        startListener(preferredPort: 3000) { [weak self] boundPort in
            if let boundPort = boundPort {
                self?.port = boundPort
                completion(boundPort)
            } else {
                // Fallback to any available ephemeral port if 3000 is occupied
                self?.startListener(preferredPort: nil) { fallbackPort in
                    let finalPort = fallbackPort ?? 3000
                    self?.port = finalPort
                    completion(finalPort)
                }
            }
        }
    }

    func stop() {
        listener?.cancel()
        listener = nil
    }

    private func startListener(preferredPort: UInt16?, completion: @escaping (UInt16?) -> Void) {
        do {
            let params = NWParameters.tcp
            params.allowLocalEndpointReuse = true
            let nwPort: NWEndpoint.Port = preferredPort.flatMap { NWEndpoint.Port(rawValue: $0) } ?? .any
            let newListener = try NWListener(using: params, on: nwPort)

            var didComplete = false
            newListener.stateUpdateHandler = { state in
                switch state {
                case .ready:
                    if !didComplete {
                        didComplete = true
                        completion(newListener.port?.rawValue)
                    }
                case .failed:
                    if !didComplete {
                        didComplete = true
                        newListener.cancel()
                        completion(nil)
                    }
                default:
                    break
                }
            }

            newListener.newConnectionHandler = { [weak self] connection in
                self?.handleConnection(connection)
            }

            self.listener = newListener
            newListener.start(queue: queue)
        } catch {
            completion(nil)
        }
    }

    private func handleConnection(_ connection: NWConnection) {
        connection.start(queue: queue)
        connection.receive(minimumIncompleteLength: 1, maximumLength: 65536) { [weak self] data, _, _, error in
            guard let self = self, let data = data, !data.isEmpty, error == nil else {
                connection.cancel()
                return
            }

            let requestText = String(data: data, encoding: .utf8) ?? ""
            let firstLine = requestText.components(separatedBy: "\r\n").first ?? ""
            let parts = firstLine.components(separatedBy: " ")
            let method = parts.count > 0 ? parts[0] : "GET"
            let rawPath = parts.count > 1 ? parts[1] : "/"
            let path = rawPath.components(separatedBy: "?").first ?? "/"

            let response = self.route(method: method, path: path)
            connection.send(content: response, completion: .contentProcessed { _ in
                connection.cancel()
            })
        }
    }

    private func route(method: String, path: String) -> Data {
        if method == "OPTIONS" {
            return httpResponse(status: "204 No Content", contentType: "text/plain", body: Data())
        }

        if path == "/api/health" {
            let json = #"{"ok":true,"platform":"ios"}"#.data(using: .utf8) ?? Data()
            return httpResponse(status: "200 OK", contentType: "application/json; charset=utf-8", body: json)
        }

        if path == "/api/torrents" {
            let json = "[]".data(using: .utf8) ?? Data()
            return httpResponse(status: "200 OK", contentType: "application/json; charset=utf-8", body: json)
        }

        let cleanPath = (path == "/" || path.isEmpty) ? "index.html" : String(path.dropFirst())
        if cleanPath.contains("..") {
            return httpResponse(status: "403 Forbidden", contentType: "text/plain", body: Data("Forbidden".utf8))
        }

        if let wwwRoot = Bundle.main.resourceURL?.appendingPathComponent("www") {
            let fileURL = wwwRoot.appendingPathComponent(cleanPath)
            if let fileData = try? Data(contentsOf: fileURL) {
                return httpResponse(
                    status: "200 OK",
                    contentType: mimeType(for: fileURL.pathExtension),
                    body: fileData
                )
            }
        }

        return httpResponse(status: "404 Not Found", contentType: "text/plain", body: Data("Not Found".utf8))
    }

    private func httpResponse(status: String, contentType: String, body: Data) -> Data {
        var header = "HTTP/1.1 \(status)\r\n"
        header += "Content-Type: \(contentType)\r\n"
        header += "Content-Length: \(body.count)\r\n"
        header += "Access-Control-Allow-Origin: *\r\n"
        header += "Access-Control-Allow-Methods: GET, POST, DELETE, OPTIONS\r\n"
        header += "Access-Control-Allow-Headers: Content-Type\r\n"
        header += "Cache-Control: no-store\r\n"
        header += "Connection: close\r\n\r\n"

        var response = Data(header.utf8)
        response.append(body)
        return response
    }

    private func mimeType(for ext: String) -> String {
        switch ext.lowercased() {
        case "html", "htm": return "text/html; charset=utf-8"
        case "js", "mjs": return "application/javascript; charset=utf-8"
        case "css": return "text/css; charset=utf-8"
        case "json": return "application/json; charset=utf-8"
        case "png": return "image/png"
        case "jpg", "jpeg": return "image/jpeg"
        case "svg": return "image/svg+xml"
        case "ico": return "image/x-icon"
        case "zip": return "application/zip"
        default: return "application/octet-stream"
        }
    }
}
