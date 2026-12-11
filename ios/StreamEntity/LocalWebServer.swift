import Foundation
import StreamEngine

final class LocalWebServer {
    private(set) var port: UInt16 = 3000

    func start(completion: @escaping (UInt16) -> Void) {
        DispatchQueue.global(qos: .userInitiated).async {
            let wwwPath = Bundle.main.resourceURL?.appendingPathComponent("www").path ?? ""
            let cachesURL = FileManager.default.urls(for: .cachesDirectory, in: .userDomainMask).first
                ?? FileManager.default.temporaryDirectory
            let cachePath = cachesURL.appendingPathComponent("StreamEntityTorrents").path

            var boundPort: Int = 0
            var error: NSError?
            let ok = StreamengineStart(cachePath, wwwPath, 3000, &boundPort, &error)
            if !ok, let error = error {
                print("[StreamEntity] Engine start error: \(error.localizedDescription)")
            }
            let finalPort = (ok && boundPort > 0) ? UInt16(boundPort) : 3000
            self.port = finalPort
            DispatchQueue.main.async {
                completion(finalPort)
            }
        }
    }

    func stop() {
        StreamengineStop()
    }
}
