//// The linter extension's top module (albedo-suite). It exports the
//// constructor the extension registry (`albedo/composition/extensions`)
//// installs, and the registry imports only this module.

import albedo_ext_linter/extension as linter
import albedo_sdk/extension

pub fn extension() -> extension.Extension {
  linter.extension()
}
