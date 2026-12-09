//// The formatter extension's top module (albedo-suite). It exports the
//// constructor the extension registry (`albedo/composition/extensions`)
//// installs, and the registry imports only this module.

import albedo_ext_formatter/extension as formatter
import albedo_sdk/extension

pub fn extension() -> extension.Extension {
  formatter.extension()
}
