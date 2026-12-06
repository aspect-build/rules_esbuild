// Disabled in browser bundles by the "browser" field of package.json.
const crypto = require('crypto')

module.exports = { hasCrypto: typeof crypto.randomBytes === 'function' }
