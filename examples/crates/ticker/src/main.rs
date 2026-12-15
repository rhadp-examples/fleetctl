//! `ticker`, the example workload that QM runs from the OS image: it writes
//! `<name>: <message>` at an interval and answers a health check. The
//! engine is the library of this crate, which `tocker` runs too.

fn main() -> std::process::ExitCode {
    ticker::main(&ticker::TICKER)
}
