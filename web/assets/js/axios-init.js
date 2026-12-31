axios.defaults.headers.post['Content-Type'] = 'application/x-www-form-urlencoded; charset=UTF-8';
axios.defaults.headers.common['X-Requested-With'] = 'XMLHttpRequest';

axios.interceptors.request.use(
    (config) => {
        if (config.data instanceof FormData) {
            config.headers['Content-Type'] = 'multipart/form-data';
        } else {
            config.data = Qs.stringify(config.data, {
                arrayFormat: 'repeat',
            });
        }
        return config;
    },
    (error) => Promise.reject(error),
);

axios.interceptors.response.use(
    (response) => response,
    (error) => {
        if (error.response) {
            const obj = error.response.data && error.response.data.obj;
            if (obj && obj.twoFactorEnrollmentRequired && obj.redirect) {
                const norm = (p) => String(p || '').replace(/\/+$/, '');
                let targetPath = obj.redirect;
                try { targetPath = new URL(obj.redirect, window.location.origin).pathname; } catch (e) {}
                if (norm(window.location.pathname) !== norm(targetPath)) {
                    window.location.assign(obj.redirect);
                }
                return Promise.reject(error);
            }
            const statusCode = error.response.status;
            // Check the status code
            if (statusCode === 401) { // Unauthorized
                return window.location.reload();
            }
        }
        return Promise.reject(error);
    }
);
