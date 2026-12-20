use std::path::Path;

#[cfg(unix)]
mod imp {
    use std::ffi::{c_int, c_void};
    use std::fs::File;
    use std::os::unix::io::AsRawFd;
    use std::path::Path;
    use std::ptr;

    const PROT_READ: c_int = 1;
    const MAP_PRIVATE: c_int = 2;
    const MAP_FAILED: *mut c_void = !0usize as *mut c_void;

    unsafe extern "C" {
        fn mmap(addr: *mut c_void, len: usize, prot: c_int, flags: c_int, fd: c_int, offset: i64) -> *mut c_void;
        fn munmap(addr: *mut c_void, len: usize) -> c_int;
    }

    pub struct MappedFile {
        ptr: *mut c_void,
        len: usize,
    }

    // Read-only MAP_PRIVATE mapping is safe to share and drop across threads.
    unsafe impl Send for MappedFile {}
    unsafe impl Sync for MappedFile {}

    impl MappedFile {
        pub fn open(path: &Path) -> Result<Self, String> {
            let file = File::open(path).map_err(|e| format!("open {}: {e}", path.display()))?;
            let meta = file.metadata().map_err(|e| format!("stat {}: {e}", path.display()))?;
            if !meta.is_file() {
                return Err(format!("not a regular file: {}", path.display()));
            }
            let len_u64 = meta.len();
            if len_u64 == 0 {
                return Err(format!("empty model file: {}", path.display()));
            }
            let len = usize::try_from(len_u64).map_err(|_| format!("model file too large: {}", path.display()))?;
            let ptr = unsafe { mmap(ptr::null_mut(), len, PROT_READ, MAP_PRIVATE, file.as_raw_fd(), 0) };
            if ptr == MAP_FAILED || ptr.is_null() {
                return Err(format!("mmap failed for {}: {}", path.display(), std::io::Error::last_os_error()));
            }
            Ok(Self { ptr, len })
        }

        pub fn as_slice(&self) -> &[u8] {
            unsafe { std::slice::from_raw_parts(self.ptr as *const u8, self.len) }
        }
    }

    impl Drop for MappedFile {
        fn drop(&mut self) {
            if !self.ptr.is_null() && self.len > 0 {
                unsafe {
                    let _ = munmap(self.ptr, self.len);
                }
                self.ptr = ptr::null_mut();
                self.len = 0;
            }
        }
    }
}

#[cfg(not(unix))]
mod imp {
    use std::fs;
    use std::path::Path;

    pub struct MappedFile {
        words: Vec<u32>,
        len: usize,
    }

    impl MappedFile {
        pub fn open(path: &Path) -> Result<Self, String> {
            let bytes = fs::read(path).map_err(|e| format!("read {}: {e}", path.display()))?;
            if bytes.is_empty() {
                return Err(format!("empty model file: {}", path.display()));
            }
            let len = bytes.len();
            let mut words = vec![0u32; len.div_ceil(4)];
            let dst = unsafe { std::slice::from_raw_parts_mut(words.as_mut_ptr() as *mut u8, len) };
            dst.copy_from_slice(&bytes);
            Ok(Self { words, len })
        }

        pub fn as_slice(&self) -> &[u8] {
            unsafe { std::slice::from_raw_parts(self.words.as_ptr() as *const u8, self.len) }
        }
    }
}

pub use imp::MappedFile;

#[inline]
pub fn open(path: &Path) -> Result<MappedFile, String> {
    MappedFile::open(path)
}

#[cfg(all(target_os = "linux", target_env = "gnu"))]
pub fn trim_allocator() {
    unsafe extern "C" {
        fn malloc_trim(pad: usize) -> std::ffi::c_int;
    }
    unsafe {
        let _ = malloc_trim(0);
    }
}

#[cfg(not(all(target_os = "linux", target_env = "gnu")))]
pub fn trim_allocator() {}
